package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func randomID() (string, error) {
	var b [16]byte
	_, err := rand.Read(b[:])
	return hex.EncodeToString(b[:]), err
}

func channel() (net.Conn, *os.File, error) {
	fd, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, nil, err
	}
	syscall.CloseOnExec(fd[0])
	syscall.CloseOnExec(fd[1])
	local := os.NewFile(uintptr(fd[0]), "local")
	guest := os.NewFile(uintptr(fd[1]), "guest")
	c, err := net.FileConn(local)
	local.Close()
	if err != nil {
		guest.Close()
		return nil, nil, err
	}
	return c, guest, nil
}

type vm struct {
	serial   net.Conn
	lines    *bufio.Scanner
	enc      *json.Encoder
	dec      *json.Decoder
	observed observedVM
	// Set only after a trial restores its saved baseline and leaves CPUs paused.
	pausedAtCheckpoint bool
}

func (v *vm) qmp(cmd string, args map[string]string) (json.RawMessage, error) {
	msg := map[string]any{"execute": cmd}
	if args != nil {
		msg["arguments"] = args
	}
	if err := v.enc.Encode(msg); err != nil {
		return nil, fmt.Errorf("send QMP %s: %w", cmd, err)
	}
	for {
		var reply struct {
			Result json.RawMessage        `json:"return"`
			Error  *struct{ Desc string } `json:"error"`
		}
		if err := v.dec.Decode(&reply); err != nil {
			return nil, fmt.Errorf("read QMP %s: %w", cmd, err)
		}
		if reply.Error != nil {
			return nil, errors.New(reply.Error.Desc)
		}
		if reply.Result != nil {
			return reply.Result, nil
		}
	}
}
func (v *vm) simple(cmd string) error { _, err := v.qmp(cmd, nil); return err }
func (v *vm) snapshot(cmd string) error {
	raw, err := v.qmp("human-monitor-command", map[string]string{"command-line": cmd})
	if err != nil {
		return fmt.Errorf("snapshot %s: %w", cmd, err)
	}
	var msg string
	if err = json.Unmarshal(raw, &msg); err != nil {
		return err
	}
	if strings.TrimSpace(msg) != "" {
		return errors.New(msg)
	}
	return nil
}

// The branch tag belongs to this worker's private image. QEMU replaces an
// existing snapshot of the same name, including its guest RAM and disk state.
func (v *vm) saveStopped() error {
	if v.pausedAtCheckpoint {
		return nil
	}
	if err := v.simple("stop"); err != nil {
		return err
	}
	return v.snapshot("savevm branch")
}

// Restore the group's saved baseline before delivering a trial result.
// A protocol or snapshot error invalidates the entire private worker.
func (v *vm) trial(command string, refresh bool) (int, []byte, error) {
	if refresh {
		if err := v.saveStopped(); err != nil {
			return 0, nil, err
		}
		if err := v.simple("cont"); err != nil {
			return 0, nil, err
		}
	}
	status, out, err := v.execute(command)
	if err != nil {
		return 0, nil, err
	}
	if err := v.simple("stop"); err != nil {
		return 0, nil, err
	}
	if err := v.snapshot("loadvm branch"); err != nil {
		return 0, nil, err
	}
	// Keep background guest processes at the baseline while awaiting input.
	v.pausedAtCheckpoint = true
	return status, out, nil
}
func (v *vm) readUntil(prefix string) (string, error) {
	for v.lines.Scan() {
		line := v.lines.Text()
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix), nil
		}
	}
	if err := v.lines.Err(); err != nil {
		return "", err
	}
	return "", io.ErrUnexpectedEOF
}
func (v *vm) startCommand(command string) (string, error) {
	payload := base64.StdEncoding.EncodeToString([]byte(command))
	if len(payload) > 65536 {
		return "", errors.New("command exceeds the 64 KiB encoded limit")
	}
	id, err := randomID()
	if err != nil {
		return "", err
	}
	if v.pausedAtCheckpoint {
		if err := v.simple("cont"); err != nil {
			return "", err
		}
		v.pausedAtCheckpoint = false
	}
	if _, err = fmt.Fprintf(v.serial, "%s %s\n", id, payload); err != nil {
		return "", err
	}
	return "AB_RESULT " + id + " ", nil
}

func (v *vm) execute(command string) (int, []byte, error) {
	result, err := v.startCommand(command)
	if err != nil {
		return 1, nil, err
	}
	line, err := v.readUntil(result)
	if err != nil {
		return 1, nil, err
	}
	return decodeResult(line)
}

func decodeResult(line string) (int, []byte, error) {
	status, data, ok := strings.Cut(line, " ")
	code, err := strconv.Atoi(status)
	if !ok || err != nil || code < 0 || code > 255 {
		return 1, nil, errors.New("invalid guest result")
	}
	out, err := base64.StdEncoding.DecodeString(data)
	return code, out, err
}

// The supervisor owns QEMU and inherits the active locks. EOF from the CLI
// kills QEMU even if the CLI was terminated with SIGKILL.
func supervise(args []string) error {
	if len(args) < 3 {
		return errors.New("invalid supervisor invocation")
	}
	n, err := strconv.Atoi(args[0])
	// Init passes the control sockets. Workers also pass their two leases,
	// and a bulk export passes one additional socket.
	if err != nil || (n != 2 && n != 4 && n != 5) {
		return errors.New("invalid descriptor count")
	}
	profile, ok := machineFor(args[1])
	if !ok {
		return errors.New("unknown supervisor backend")
	}
	cmd := exec.Command("qemu-system-"+profile.arch, args[2:]...)
	cmd.Stderr = os.Stderr
	for i := 0; i < n; i++ {
		cmd.ExtraFiles = append(cmd.ExtraFiles, os.NewFile(uintptr(i+3), "qemu"))
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	go func() { var b [1]byte; os.Stdin.Read(b[:]); cmd.Process.Kill() }()
	return cmd.Wait()
}

// Keep launch diagnostics for failures. Successful turns reserve stderr for
// their JSON metrics, including on hosts where QEMU reports a CPU warning.
type launchDiagnostics struct{ buf bytes.Buffer }

func (d *launchDiagnostics) Write(p []byte) (int, error) {
	const limit = 8192
	d.buf.Write(p[:min(len(p), limit-d.buf.Len())])
	return len(p), nil
}

func withVM(ctx context.Context, dir, disk string, runtime vmRuntime, resume bool, locks []*os.File, exportPort *os.File, fn func(*vm) error) (err error) {
	p, ok := machineFor(runtime.backend)
	if !ok {
		return fmt.Errorf("unknown backend %q", runtime.backend)
	}
	serial, sfd, err := channel()
	if err != nil {
		return err
	}
	defer serial.Close()
	defer sfd.Close()
	monitor, mfd, err := channel()
	if err != nil {
		return err
	}
	defer monitor.Close()
	defer mfd.Close()
	files := []*os.File{sfd, mfd}
	if exportPort != nil {
		if !runtime.virtioExport {
			return errors.New("checkpoint has no virtio export device")
		}
		files = append(files, exportPort)
	}
	files = append(files, locks...)
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "_supervise", strconv.Itoa(len(files)), runtime.backend, "-machine", p.machine, "-accel", p.accel,
		"-cpu", p.cpu, "-m", fmt.Sprintf("%dM", runtime.memoryMiB), "-smp", "1", "-nodefaults", "-display", "none", "-nic", "none", "-no-reboot", "-S",
		"-kernel", "Image", "-initrd", "initrd.gz", "-append", "console="+p.console+" quiet panic=-1 rdinit=/init",
		"-drive", "if=none,id=state,format=qcow2,file="+disk, "-device", "virtio-blk-device,drive=state",
		"-chardev", "socket,id=serial,fd=3", "-serial", "chardev:serial", "-chardev", "socket,id=management,fd=4", "-mon", "chardev=management,mode=control")
	cmd.Dir = dir
	if runtime.virtioExport {
		chardev := "null,id=export"
		if exportPort != nil {
			chardev = "socket,id=export,fd=5"
		}
		controller := "virtio-serial-device,id=exportbus"
		if p.arch == "aarch64" {
			controller = "virtio-serial-pci,id=exportbus"
		}
		cmd.Args = append(cmd.Args, "-chardev", chardev, "-device", controller, "-device",
			"virtserialport,bus=exportbus.0,nr=1,chardev=export,name=org.branches.export")
	}
	cmd.ExtraFiles = files
	var diagnostics launchDiagnostics
	cmd.Stderr = &diagnostics
	owner, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		owner.Close()
		return err
	}
	sfd.Close()
	mfd.Close()
	waited := false
	defer func() {
		owner.Close()
		if !waited {
			cmd.Wait()
		}
		if message := strings.TrimSpace(diagnostics.buf.String()); err != nil && message != "" {
			err = fmt.Errorf("%w: %s", err, message)
		}
	}()
	deadline, _ := ctx.Deadline()
	if err = serial.SetDeadline(deadline); err != nil {
		return err
	}
	if err = monitor.SetDeadline(deadline); err != nil {
		return err
	}
	// Interrupt an in-flight guest command or snapshot. The supervisor is reaped
	// before the caller releases its leases and removes the private image.
	stop := context.AfterFunc(ctx, func() {
		serial.Close()
		monitor.Close()
	})
	defer stop()
	v := vm{serial: serial, lines: bufio.NewScanner(serial), enc: json.NewEncoder(monitor), dec: json.NewDecoder(monitor)}
	v.lines.Buffer(make([]byte, 4096), 2<<20)
	var hello struct {
		QMP *struct {
			Version struct {
				Qemu    struct{ Major, Minor, Micro int }
				Package string
			}
		}
	}
	if err = v.dec.Decode(&hello); err != nil {
		return fmt.Errorf("read QMP greeting: %w", err)
	}
	if hello.QMP == nil || hello.QMP.Version.Qemu.Major < 1 {
		return errors.New("invalid QMP greeting")
	}
	if err = v.simple("qmp_capabilities"); err != nil {
		return err
	}
	build := hello.QMP.Version
	version := fmt.Sprintf("%d.%d.%d", build.Qemu.Major, build.Qemu.Minor, build.Qemu.Micro)
	if build.Package != "" {
		version += " " + build.Package
	}
	v.observed, err = v.observe(version)
	if err != nil {
		return err
	}
	if !runtime.accepts(v.observed, resume) {
		return fmt.Errorf("incompatible VM for %s (saved QEMU %q RAM %d MiB, observed %s QEMU %q KVM enabled=%t RAM %d bytes)", runtime.backend, runtime.version, runtime.memoryMiB, v.observed.arch, v.observed.version, v.observed.kvm, v.observed.baseMemory)
	}
	if resume {
		if err = v.snapshot("loadvm branch"); err != nil {
			return err
		}
	}
	if err = v.simple("cont"); err != nil {
		return err
	}
	if !resume {
		if _, err = v.readUntil("AB_READY"); err != nil {
			return fmt.Errorf("wait for guest readiness on %s: %w", p.console, err)
		}
	}
	if err = fn(&v); err != nil {
		return err
	}
	if err = v.simple("quit"); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waited = true
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		owner.Close()
		<-done
		return errors.New("QEMU exit timed out")
	}
}

func runTool(args ...string) error {
	return runToolContext(context.Background(), args...)
}

func runToolContext(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var msg bytes.Buffer
	cmd.Stderr = &msg
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", args[0], err, strings.TrimSpace(msg.String()))
	}
	return nil
}

// Stage binary stdin inside the restored guest. Each UART frame fits inside
// the Linux TTY input buffer, including both layers of base64 encoding.
func (v *vm) executeWithInput(command string, input []byte) (int, []byte, error) {
	if input == nil {
		return v.execute(command)
	}
	id, err := randomID()
	if err != nil {
		return 1, nil, err
	}
	path := "/run/branches-input-" + id
	guestCmd := func(script string) error {
		status, out, err := v.execute(script)
		if err != nil {
			return err
		}
		if status != 0 {
			return fmt.Errorf("stage guest input: exit %d: %s", status, out)
		}
		return nil
	}
	if err := guestCmd("umask 077; set -C; : > " + path); err != nil {
		return 1, nil, err
	}
	const chunk = 1536
	for offset := 0; offset < len(input); offset += chunk {
		data := input[offset:min(offset+chunk, len(input))]
		text := base64.StdEncoding.EncodeToString(data)
		if err := guestCmd("printf %s '" + text + "' | base64 -d >> " + path); err != nil {
			return 1, nil, err
		}
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(input))
	if err := guestCmd("echo '" + hash + "  " + path + "' | sha256sum -c - >/dev/null"); err != nil {
		return 1, nil, err
	}
	// Redirect stdin in the guest script itself, preserving heredocs and exec.
	status, out, err := v.execute("exec < " + path + "\n" + command)
	if err != nil {
		return 1, nil, err
	}
	if err := guestCmd("rm -f " + path); err != nil {
		return 1, nil, err
	}
	return status, out, nil
}
