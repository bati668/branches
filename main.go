package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const usage = `branches [--store PATH] [--timeout SECONDS] COMMAND

  guest [--arch arm64|amd64] [--cache DIR] [--go] OUTPUT  build an offline Linux guest
  init --kernel IMAGE --initrd INITRD [--workspace-tar FILE|-] [--backend arm64-tcg|amd64-tcg|amd64-kvm] [--memory-mib N] [--max-active N] [--export-transport console|virtio]
  fork PARENT NAME [NAME ...]          create dormant branches
  turn [--wait DURATION] [--stdin] [--metrics] NAME SHELL_COMMAND
                                       run and commit a guest command
  session [--wait DURATION] NAME       send JSON exec, trial, commit or abort requests to one VM
  race [--parallel N] [--wait DURATION] [--at RECEIPT] --test COMMAND NAME EDIT [EDIT ...]
                                       commit the first candidate that passes
  adopt PARENT CHILD --at RECEIPT      adopt a reviewed checkpoint
  export [--via auto|console|virtio] NAME --at RECEIPT OUTPUT   write /work as a verified tar.gz
  info | head NAME | list | drop NAME ... | gc`

var branchName = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9_.-]{0,95}$")

func namesValid(names []string) error {
	for _, n := range names {
		if !branchName.MatchString(n) {
			return fmt.Errorf("invalid branch name: %q", n)
		}
	}
	return nil
}

// The original CLI allowed options on either side of branch names.
// Parse each leading option group, preserving positional arguments and "--".
func operands(f *flag.FlagSet, args []string) ([]string, error) {
	var names []string
	for len(args) > 0 {
		if args[0] == "--" {
			return append(names, args[1:]...), nil
		}
		if !strings.HasPrefix(args[0], "-") || args[0] == "-" {
			names = append(names, args[0])
			args = args[1:]
			continue
		}
		// Parse one option at a time so a later "--" can still quote operands.
		key, _, hasValue := strings.Cut(strings.TrimLeft(args[0], "-"), "=")
		n := 1
		if opt := f.Lookup(key); opt != nil && !hasValue {
			if boolean, ok := opt.Value.(interface{ IsBoolFlag() bool }); !ok || !boolean.IsBoolFlag() {
				if len(args) > 1 {
					n++
				}
			}
		}
		if err := f.Parse(args[:n]); err != nil {
			return nil, err
		}
		args = args[n:]
	}
	return names, nil
}

func runCLI(args []string) (int, error) {
	f := flag.NewFlagSet("branches", flag.ContinueOnError)
	dir := f.String("store", ".branches", "store path")
	seconds := f.Int("timeout", 60, "VM deadline in seconds")
	f.Usage = func() { fmt.Fprintln(f.Output(), usage) }
	if err := f.Parse(args); err != nil {
		return 1, err
	}
	if *seconds < 1 {
		return 1, errors.New("timeout must be positive")
	}
	args = f.Args()
	if len(args) == 0 {
		f.Usage()
		return 2, nil
	}
	cmd, args := args[0], args[1:]
	timeout := time.Duration(*seconds) * time.Second
	store, err := filepath.Abs(*dir)
	if err != nil {
		return 1, err
	}
	flags := flag.NewFlagSet(cmd, flag.ContinueOnError)
	var wait time.Duration
	if cmd == "turn" || cmd == "session" || cmd == "export" || cmd == "race" {
		flags.DurationVar(&wait, "wait", 0, "maximum time to wait for an execution slot")
	}
	if cmd == "guest" {
		cache := flags.String("cache", "", "verified asset directory")
		arch := flags.String("arch", "arm64", "guest architecture")
		goSDK := flags.Bool("go", false, "include the pinned Linux Go toolchain")
		if err := flags.Parse(args); err != nil {
			return 1, err
		}
		if flags.NArg() != 1 {
			return 1, errors.New("guest [--cache DIR] OUTPUT")
		}
		return 0, buildGuest(flags.Arg(0), *cache, *arch, *goSDK)
	}
	if cmd == "init" {
		kernel := flags.String("kernel", "", "Linux kernel")
		initrd := flags.String("initrd", "", "initial RAM disk")
		slots := flags.Int("max-active", 4, "execution slots")
		memory := flags.Int64("memory-mib", defaultMemoryMiB, "RAM per active guest in MiB")
		backend := flags.String("backend", defaultBackend, "checkpoint runtime")
		transport := flags.String("export-transport", "console", "workspace export device (console or virtio)")
		workspace := flags.String("workspace-tar", "", "seed /work at boot from tar or tar.gz (use - for stdin)")
		if err := flags.Parse(args); err != nil {
			return 1, err
		}
		if flags.NArg() != 0 {
			return 1, errors.New("unexpected init arguments")
		}
		var input io.Reader
		if *workspace == "-" {
			input = os.Stdin
		} else if *workspace != "" {
			file, err := os.Open(*workspace)
			if err != nil {
				return 1, err
			}
			defer file.Close()
			input = file
		}
		return 0, initStore(store, *kernel, *initrd, *backend, *transport, *slots, *memory, timeout, input)
	}
	db, err := openStore(store, "")
	if err != nil {
		return 1, err
	}
	defer db.Close()
	var output any
	switch cmd {
	case "race":
		at := flags.String("at", "", "required starting generation")
		check := flags.String("test", "", "acceptance command shared by all candidates")
		parallel := flags.Int("parallel", 2, "maximum concurrent candidates")
		names, err := operands(flags, args)
		if err != nil {
			return 1, err
		}
		if len(names) < 2 || strings.TrimSpace(*check) == "" || *parallel < 1 || wait < 0 {
			return 1, errors.New("race requires NAME, at least one edit, --test COMMAND, positive parallelism and nonnegative wait")
		}
		if err := namesValid(names[:1]); err != nil {
			return 1, err
		}
		signals, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		ctx, cancel := context.WithTimeout(signals, timeout)
		defer cancel()
		output, err = raceWorkspace(ctx, store, db, names[0], *at, *check, names[1:], *parallel, wait)
		if err != nil {
			return 1, err
		}
	case "export":
		at := flags.String("at", "", "generation receipt to export")
		via := flags.String("via", "auto", "archive transfer route (auto, console or virtio)")
		names, err := operands(flags, args)
		if err != nil {
			return 1, err
		}
		if len(names) != 2 || *at == "" || wait < 0 {
			return 1, errors.New("export [--wait DURATION] [--via auto|console|virtio] NAME --at RECEIPT OUTPUT")
		}
		if err := namesValid(names[:1]); err != nil {
			return 1, err
		}
		output, err = exportWorkspace(store, db, names[0], *at, names[1], *via, timeout, wait)
		if err != nil {
			return 1, err
		}
	case "info":
		if len(args) != 0 {
			return 1, errors.New("info takes no arguments")
		}
		r, err := loadRuntime(db)
		if err != nil {
			return 1, err
		}
		p, _ := machineFor(r.backend)
		transport := "console"
		if r.virtioExport {
			transport = "virtio"
		}
		output = struct {
			Backend         string `json:"backend"`
			Target          string `json:"target"`
			Accelerator     string `json:"accelerator"`
			Machine         string `json:"machine"`
			QEMUVersion     string `json:"qemu_version,omitempty"`
			MemoryMiB       int64  `json:"memory_mib"`
			ExportTransport string `json:"export_transport"`
		}{r.backend, p.arch, p.accel, p.machine, r.version, r.memoryMiB, transport}
	case "session":
		names, err := operands(flags, args)
		if err != nil {
			return 1, err
		}
		if wait < 0 {
			return 1, errors.New("--wait must be nonnegative")
		}
		if len(names) != 1 {
			return 1, errors.New("session requires one branch name")
		}
		if err := namesValid(names); err != nil {
			return 1, err
		}
		return session(store, db, names[0], timeout, wait, os.Stdin, os.Stdout)
	case "turn":
		withInput := flags.Bool("stdin", false, "pass up to 8 MiB of standard input to the guest command")
		metrics := flags.Bool("metrics", false, "emit timing and receipt on stderr")
		names, err := operands(flags, args)
		if err != nil {
			return 1, err
		}
		if wait < 0 {
			return 1, errors.New("--wait must be nonnegative")
		}
		if len(names) != 2 {
			return 1, errors.New("turn [--metrics] NAME COMMAND")
		}
		if err := namesValid(names[:1]); err != nil {
			return 1, err
		}
		var input []byte
		if *withInput {
			const limit = 8 << 20
			input, err = io.ReadAll(io.LimitReader(os.Stdin, limit+1))
			if err != nil {
				return 1, err
			}
			if len(input) > limit {
				return 1, errors.New("turn stdin exceeds 8 MiB")
			}
		}
		start := time.Now()
		result, err := turn(store, db, names[0], names[1], input, timeout, wait)
		if err != nil {
			return 1, err
		}
		if _, err = os.Stdout.Write(result.response); err != nil {
			return 1, err
		}
		if *metrics {
			result.TotalMS = millis(start)
			if err = json.NewEncoder(os.Stderr).Encode(result); err != nil {
				return 1, err
			}
		}
		return result.status, nil
	case "fork":
		if len(args) < 2 {
			return 1, errors.New("fork requires a parent and at least one new name")
		}
		if err := namesValid(args); err != nil {
			return 1, err
		}
		start := time.Now()
		if err := fork(db, args[0], args[1:]); err != nil {
			return 1, err
		}
		output = map[string]any{"forked": len(args) - 1, "transaction_ms": millis(start)}
	case "adopt":
		receipt := flags.String("at", "", "reviewed generation")
		names, err := operands(flags, args)
		if err != nil {
			return 1, err
		}
		if len(names) != 2 || *receipt == "" {
			return 1, errors.New("adopt PARENT CHILD --at RECEIPT")
		}
		if err := namesValid(names); err != nil {
			return 1, err
		}
		h, err := adopt(db, names[0], names[1], *receipt)

		if err != nil {
			return 1, err
		}
		_, err = fmt.Println(h.receipt())
		return 0, err
	case "head":
		if len(args) != 1 {
			return 1, errors.New("head requires a branch name")
		}
		h, err := lookup(db, args[0])
		if err != nil {
			return 1, err
		}
		_, err = fmt.Println(h.receipt())
		return 0, err
	case "drop":
		if len(args) == 0 {
			return 1, errors.New("drop requires at least one branch name")
		}
		return 0, transaction(db, func(tx *sql.Tx) error {
			for _, n := range args {
				r, err := tx.Exec("DELETE FROM branches WHERE name=?", n)
				if err != nil {
					return err
				}
				count, err := r.RowsAffected()
				if err != nil {
					return err
				}
				if count == 0 {
					return fmt.Errorf("unknown branch: %s", n)
				}
			}
			return nil
		})
	case "list":
		if len(args) > 0 {
			return 1, errors.New("list takes no arguments")
		}
		rows, err := db.Query("SELECT name,image FROM branches ORDER BY name")
		if err != nil {
			return 1, err
		}
		defer rows.Close()
		for rows.Next() {
			var n, i string
			if err := rows.Scan(&n, &i); err != nil {
				return 1, err
			}
			if _, err := fmt.Printf("%s\t%s\n", n, i); err != nil {
				return 1, err
			}
		}
		return 0, rows.Err()
	case "gc":
		if len(args) > 0 {
			return 1, errors.New("gc takes no arguments")
		}
		n, err := collect(store, db)
		if err != nil {
			return 1, err
		}
		output = map[string]int{"deleted": n}
	default:
		return 1, fmt.Errorf("unknown command %q\n%s", cmd, usage)
	}
	return 0, json.NewEncoder(os.Stdout).Encode(output)
}

func main() {
	var code int
	var err error
	if len(os.Args) > 1 && os.Args[1] == "_supervise" {
		err = supervise(os.Args[2:])
	} else {
		code, err = runCLI(os.Args[1:])
	}
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "branches:", strings.TrimSpace(err.Error()))
		code = 1
	}
	os.Exit(code)
}
