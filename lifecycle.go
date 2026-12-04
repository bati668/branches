package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
)

var imageName = regexp.MustCompile("^[0-9a-f]{32}\\.qcow2$")

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
func initStore(dir, kernel, initrd, backend, transport string, slots int, memoryMiB int64, timeout time.Duration, workspace io.Reader) error {
	if _, ok := machineFor(backend); !ok {
		return fmt.Errorf("unknown backend %q", backend)
	}
	if backend == "amd64-kvm" && runtime.GOOS != "linux" {
		return errors.New("amd64-kvm requires an x86 Linux host with access to /dev/kvm")
	}
	if !validMemoryMiB(memoryMiB) {
		return errors.New("--memory-mib must be positive and representable in bytes")
	}
	if transport != "console" && transport != "virtio" {
		return fmt.Errorf("unknown export transport %q", transport)
	}
	profile := vmRuntime{backend: backend, memoryMiB: memoryMiB, virtioExport: transport == "virtio"}
	if kernel == "" || initrd == "" || slots < 1 || slots > 256 {
		return errors.New("init requires --kernel, --initrd and 1…256 execution slots")
	}
	if _, err := os.Lstat(dir); err == nil {
		return fmt.Errorf("store already exists: %s", dir)
	} else if !os.IsNotExist(err) {
		return err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(parent, ".branches-init-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	for name, src := range map[string]string{"Image": kernel, "initrd.gz": initrd} {
		abs, err := filepath.Abs(src)
		if err != nil {
			return err
		}
		if err := runTool("cp", abs, filepath.Join(staging, name)); err != nil {
			return err
		}
	}
	id, err := randomID()
	if err != nil {
		return err
	}
	image := id + ".qcow2"
	var verify string
	if workspace != nil {
		verify, err = seedWorkspace(filepath.Join(staging, "initrd.gz"), workspace, id, memoryMiB)
		if err != nil {
			return fmt.Errorf("prepare workspace: %w", err)
		}
	}
	if err := runTool("qemu-img", "create", "-q", "-f", "qcow2", filepath.Join(staging, image), "32M"); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := withVM(ctx, staging, image, profile, false, nil, nil, func(v *vm) error {
		profile.version = v.observed.version
		if profile.virtioExport {
			status, diagnostic, err := v.execute(findExportPort)
			if err != nil {
				return err
			}
			if status != 0 {
				return fmt.Errorf("guest lacks the named virtio export port: %s", strings.TrimSpace(string(diagnostic)))
			}
		}
		if verify != "" {
			status, data, err := v.execute(verify)
			if err != nil {
				return fmt.Errorf("verify boot workspace: %w", err)
			}
			if status != 0 {
				return fmt.Errorf("guest workspace verification exited %d: %s", status, strings.TrimSpace(string(data)))
			}
		}
		return v.saveStopped()
	}); err != nil {
		return err
	}
	locks := filepath.Join(staging, "locks")
	if err := os.Mkdir(locks, 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(locks, "gc"), nil, 0600); err != nil {
		return err
	}
	for i := 0; i < slots; i++ {
		if err := os.WriteFile(filepath.Join(locks, fmt.Sprintf("slot-%d", i)), nil, 0600); err != nil {
			return err
		}
	}
	db, err := openStore(staging, image)
	if err != nil {
		return err
	}
	if err = saveRuntime(db, profile); err != nil {
		db.Close()
		return err
	}
	if err = db.Close(); err != nil {
		return err
	}
	for _, file := range []string{"Image", "initrd.gz", image, "heads.db", "locks", "."} {
		if err = syncPath(filepath.Join(staging, file)); err != nil {
			return err
		}
	}
	if err = os.Rename(staging, dir); err != nil {
		return err
	}
	return syncPath(parent)
}

func lockFile(path string, flags int) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), flags); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

var errCapacity = errors.New("all execution slots are busy; retry later")

func tryLease(slots []string) (*os.File, error) {
	for _, slot := range slots {
		f, err := lockFile(slot, syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			continue
		}
		return f, err
	}
	return nil, errCapacity
}

// A waiter owns no slot or checkpoint. Only lock acquisition admits the VM.
func lease(ctx context.Context, dir string, wait time.Duration) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	slots, err := filepath.Glob(filepath.Join(dir, "locks", "slot-*"))
	if err != nil {
		return nil, err
	}
	if len(slots) == 0 {
		return nil, errors.New("store has no execution slots")
	}
	end := time.Now().Add(wait)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(end) {
		end = deadline
	}
	interval := min(50*time.Millisecond, max(time.Nanosecond, wait/4))
	for {
		slot, err := tryLease(slots)
		if !errors.Is(err, errCapacity) {
			return slot, err
		}
		remaining := time.Until(end)
		if remaining <= 0 {
			return nil, errCapacity
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, errCapacity
			}
			return nil, ctx.Err()
		case <-time.After(min(remaining, interval)):
		}
		if !time.Now().Before(end) {
			return nil, errCapacity
		}
	}
}
func checkpointReadLock(ctx context.Context, dir string) (*os.File, error) {
	path := filepath.Join(dir, "locks", "gc")
	for {
		lock, err := lockFile(path, syscall.LOCK_SH|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func collect(dir string, db *sql.DB) (int, error) {
	l, err := lockFile(filepath.Join(dir, "locks", "gc"), syscall.LOCK_EX)
	if err != nil {
		return 0, err
	}
	defer l.Close()
	rows, err := db.Query("SELECT DISTINCT image FROM branches")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	live := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return 0, err
		}
		live[name] = true
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		n := entry.Name()
		if imageName.MatchString(n) && !live[n] {
			if err := os.Remove(filepath.Join(dir, n)); err != nil {
				return count, err
			}
			count++
		}
	}
	return count, nil
}
func millis(start time.Time) float64 { return float64(time.Since(start).Microseconds()) / 1000 }

type turnResult struct {
	response  []byte
	status    int
	GuestMS   float64 `json:"guest_response_ms"`
	TotalMS   float64 `json:"turn_total_ms"`
	Committed bool    `json:"committed"`
	Receipt   *string `json:"receipt"`
}

// editWorkspace publishes exactly one checkpoint if work requests a commit.
// Commands within an edit share a private VM. The original head stays visible until CAS.
func editWorkspace(ctx context.Context, dir string, db *sql.DB, name, expected string, wait time.Duration, exportPort *os.File, work func(*vm) (bool, error)) (*string, error) {
	if wait > 0 && expected == "" {
		h, err := lookup(db, name)
		if err != nil {
			return nil, err
		}
		expected = h.receipt()
	}
	slot, err := lease(ctx, dir, wait)
	if err != nil {
		return nil, err
	}
	defer slot.Close()
	lock, err := checkpointReadLock(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	prev, err := lookup(db, name)
	if err != nil {
		return nil, err
	}
	if expected != "" && prev.receipt() != expected {
		return nil, errHeadMoved
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, err := randomID()
	if err != nil {
		return nil, err
	}
	image := id + ".qcow2"
	target := filepath.Join(dir, image)
	// On an ambiguous DB error leave the image for gc, which consults durable heads.
	gcOnly := false
	defer func() {
		if !gcOnly {
			os.Remove(target)
		}
	}()
	profile, err := loadRuntime(db)
	if err != nil {
		return nil, err
	}
	flag := "--reflink=auto"
	if runtime.GOOS == "darwin" {
		flag = "-c"
	}
	if err := runToolContext(ctx, "cp", flag, filepath.Join(dir, prev.image), target); err != nil {
		return nil, err
	}
	var publish bool
	err = withVM(ctx, dir, image, profile, true, []*os.File{slot, lock}, exportPort, func(v *vm) error {
		var err error
		publish, err = work(v)
		if err != nil || !publish {
			return err
		}
		return v.saveStopped()
	})
	if err != nil {
		return nil, err
	}
	if publish {
		if err = syncPath(target); err != nil {
			return nil, err
		}
		if err = syncPath(dir); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		gcOnly = true
		current, err := commitTurn(ctx, db, prev, image)
		if err != nil {
			gcOnly = !errors.Is(err, errHeadMoved)
			return nil, err
		}
		receipt := current.receipt()
		return &receipt, nil
	}
	return nil, nil
}

func turn(dir string, db *sql.DB, name, command string, input []byte, timeout, wait time.Duration) (turnResult, error) {
	var result turnResult
	start := time.Now()
	ctx, cancel := context.WithDeadline(context.Background(), start.Add(timeout))
	defer cancel()
	receipt, err := editWorkspace(ctx, dir, db, name, "", wait, nil, func(v *vm) (bool, error) {
		var err error
		result.status, result.response, err = v.executeWithInput(command, input)
		result.GuestMS = millis(start)
		return result.status == 0, err
	})
	result.Receipt = receipt
	result.Committed = receipt != nil
	result.TotalMS = millis(start)
	return result, err
}
