package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAdmissionConformance(t *testing.T) {
	if os.Getenv("BRANCHES_LEAN") == "" {
		t.Skip("set BRANCHES_LEAN=1 with the pinned Lean on PATH")
	}
	raw, err := exec.Command("lean", "-DwarningAsError=true", "--run", "formal/Admission.lean").CombinedOutput()
	if err != nil {
		t.Fatalf("Lean: %v\n%s", err, raw)
	}
	dir := t.TempDir()
	var slots []string
	for i := 0; i < 6; i++ {
		path := filepath.Join(dir, fmt.Sprintf("slot-%d", i))
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		slots = append(slots, path)
	}
	seen := map[[2]int]bool{}
	for _, row := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		fields := strings.Fields(row)
		if len(fields) != 3 {
			t.Fatalf("invalid model row %q", row)
		}
		n, errN := strconv.Atoi(fields[0])
		mask, errMask := strconv.Atoi(fields[1])
		if errN != nil || errMask != nil || n < 1 || n > len(slots) || mask < 0 || mask >= 1<<n {
			t.Fatalf("invalid model inputs %q", row)
		}
		key := [2]int{n, mask}
		if seen[key] {
			t.Fatalf("duplicate row %q", row)
		}
		seen[key] = true
		t.Run(fmt.Sprintf("%d-%d", n, mask), func(t *testing.T) {
			for i, path := range slots[:n] {
				if mask&(1<<i) != 0 {
					lock, err := lockFile(path, syscall.LOCK_EX|syscall.LOCK_NB)
					if err != nil {
						t.Fatal(err)
					}
					defer lock.Close()
				}
			}
			slot, err := tryLease(slots[:n])
			if fields[2] == "-" {
				if slot != nil || !errors.Is(err, errCapacity) {
					t.Fatalf("full pool: %v %v", slot, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer slot.Close()
			if filepath.Base(slot.Name()) != "slot-"+fields[2] {
				t.Fatalf("model wanted slot %s; acquired %s", fields[2], slot.Name())
			}
			duplicate, err := lockFile(slot.Name(), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == nil {
				duplicate.Close()
				t.Fatal("second owner acquired claimed slot")
			}
			if !errors.Is(err, syscall.EWOULDBLOCK) {
				t.Fatal(err)
			}
		})
	}
	if len(seen) != 126 {
		t.Fatalf("model covered %d of 126 occupancy patterns", len(seen))
	}
}

func TestWaitForWorker(t *testing.T) {
	h := setupVM(t)
	h.call(t, 0, "fork", "main", "waiting")
	a, err := lease(h.dir, 0, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := lease(h.dir, 0, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	old := h.call(t, 0, "head", "waiting").stdout
	images := h.images(t)
	start := time.Now()
	blocked := h.call(t, 1, "turn", "--wait", "150ms", "waiting", stepCommand(1))
	if blocked.stderr != busyDiagnostic || time.Since(start) < 150*time.Millisecond {
		t.Fatalf("premature exit: %+v", blocked)
	}
	// Session stdin can already contain commands while its worker is pending.
	cmd := h.command("--timeout", "1", "session", "--wait", "20s", "waiting")
	cmd.Stdin = strings.NewReader("{\"op\":\"exec\",\"command\":\"echo changed > note\"}\n{\"op\":\"commit\"}\n")
	start = time.Now()
	output, err := cmd.CombinedOutput()
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(string(output), "slots are busy") || elapsed < time.Second || elapsed > 5*time.Second {
		t.Fatalf("VM deadline did not cap admission: %v %q", err, output)
	}
	if h.call(t, 0, "head", "waiting").stdout != old || h.images(t) != images {
		t.Fatal("waiting mutated the workspace")
	}
	ready := make(chan outcome, 1)
	go func() { ready <- h.invoke("turn", "--wait", "5s", "waiting", stepCommand(1)) }()
	select {
	case r := <-ready:
		t.Fatalf("admitted while both slots held: %+v", r)
	case <-time.After(150 * time.Millisecond):
	}
	a.Close()
	if r := <-ready; r.code != 0 || r.stdout != "42" {
		t.Fatalf("could not use released slot: %+v", r)
	}
	b.Close()
	h.step(t, "waiting", 0, 42)

	// The worker lease makes it observable that the client has captured its
	// starting receipt. Hold the GC lock until the name has been recycled.
	gc, err := lockFile(filepath.Join(h.dir, "locks", "gc"), syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	defer gc.Close()
	go func() { ready <- h.invoke("turn", "--wait", "5s", "waiting", stepCommand(9)) }()
	h.waitSlots(t, 1)
	h.call(t, 0, "drop", "waiting")
	h.call(t, 0, "fork", "main", "waiting")
	replacement := h.call(t, 0, "head", "waiting").stdout
	gc.Close()
	if r := <-ready; r.code != 1 || !strings.Contains(r.stderr, "branch changed") {
		t.Fatalf("pending command targeted a recycled name: %+v", r)
	}
	if h.call(t, 0, "head", "waiting").stdout != replacement {
		t.Fatal("recycled branch was modified")
	}
}
