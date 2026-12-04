package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestX86CheckpointVersion(t *testing.T) {
	if !strings.HasPrefix(os.Getenv("BRANCHES_BACKEND"), "amd64-") {
		t.Skip("select an x86 guest backend")
	}
	h := setupVM(t)
	if got := h.call(t, 0, "turn", "main", "uname -m").stdout; got != "x86_64" {
		t.Fatal(got)
	}
	before := h.call(t, 0, "head", "main").stdout
	images := h.images(t)
	db, err := openStore(h.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	spec, err := loadRuntime(db)
	if err != nil || spec.backend != os.Getenv("BRANCHES_BACKEND") || spec.version == "" {
		t.Fatal(spec, err)
	}
	t.Logf("saved backend=%s QEMU=%s", spec.backend, spec.version)
	var info map[string]any
	if err := json.Unmarshal([]byte(h.call(t, 0, "info").stdout), &info); err != nil || info["qemu_version"] != spec.version || info["backend"] != spec.backend || info["target"] != "x86_64" {
		t.Fatalf("invalid runtime info: %v %v", info, err)
	}
	if _, err = db.Exec("UPDATE vm_runtime SET qemu_version='different-build' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if r := h.call(t, 1, "turn", "main", stepCommand(9)); !strings.Contains(r.stderr, "incompatible VM") {
		t.Fatal(r)
	}
	if h.call(t, 0, "head", "main").stdout != before || h.images(t) != images {
		t.Fatal("rejected restore changed checkpoint state")
	}
	if _, err = db.Exec("UPDATE vm_runtime SET qemu_version=? WHERE id=1", spec.version); err != nil {
		t.Fatal(err)
	}
	h.step(t, "main", 0, 41)
}

func TestX86Accelerators(t *testing.T) {
	text := os.Getenv("BRANCHES_X86_PAIRS")
	if text == "" {
		t.Skip("set BRANCHES_X86_PAIRS on a Linux x86_64 KVM host")
	}
	n, err := strconv.Atoi(text)
	if err != nil || n < 1 {
		t.Fatal("invalid pair count")
	}
	guest := os.Getenv("BRANCHES_GUEST")
	if guest == "" {
		t.Fatal("set BRANCHES_GUEST to an amd64 guest")
	}
	backends := []string{"amd64-tcg", "amd64-kvm"}
	var stores [2]harness
	for i, backend := range backends {
		stores[i] = setupVMFor(t, guest, backend)
		stores[i].call(t, 0, "fork", "main", "counter", "hash")
		t.Logf("%s initial_checkpoint_ms=%.2f", backend, stores[i].initMS)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(make([]byte, 4<<20)))
	for _, work := range []struct{ name, command, suffix string }{
		{"counter", stepCommand(1), ""},
		{"hash", stepCommand(1) + "; dd if=/dev/zero bs=65536 count=64 2>/dev/null | sha256sum", "\n" + digest + "  -"},
	} {
		var guestMS, totalMS [2][]float64
		for pair := 0; pair < n; pair++ {
			for j := 0; j < 2; j++ {
				i := (j + pair) % 2
				start := time.Now()
				r := stores[i].call(t, 0, "turn", "--metrics", work.name, work.command)
				total := millis(start)
				var m turnResult
				if err := json.Unmarshal([]byte(r.stderr), &m); err != nil || !m.Committed || m.Receipt == nil || r.stdout != strconv.Itoa(42+pair)+work.suffix {
					t.Fatalf("%s %s invalid result: %+v", backends[i], work.name, r)
				}
				guestMS[i] = append(guestMS[i], m.GuestMS)
				totalMS[i] = append(totalMS[i], total)
			}
		}
		for i, h := range stores {
			h.step(t, work.name, 0, 41+n)
			g50, g95 := quantiles(guestMS[i])
			t50, t95 := quantiles(totalMS[i])
			t.Logf("%s workload=%s pairs=%d guest_ms_p50=%.2f guest_ms_p95=%.2f cli_ms_p50=%.2f cli_ms_p95=%.2f", backends[i], work.name, n, g50, g95, t50, t95)
		}
	}
}

func TestRestoreConformance(t *testing.T) {
	if os.Getenv("BRANCHES_LEAN") == "" {
		t.Skip("set BRANCHES_LEAN=1 with Lean on PATH")
	}
	raw, err := exec.Command("lean", "-DwarningAsError=true", "--run", "formal/Restore.lean").CombinedOutput()
	if err != nil {
		t.Fatalf("Lean: %v\n%s", err, raw)
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Fields(line)
		if len(f) != 7 {
			t.Fatal(line)
		}
		version := func(s string) string {
			if s == "-" {
				return ""
			}
			return s
		}
		r := vmRuntime{backend: f[0], version: version(f[1]), memoryMiB: defaultMemoryMiB}
		o := observedVM{arch: f[2], kvm: f[3] == "true", version: version(f[4]), baseMemory: defaultMemoryMiB << 20}
		if r.accepts(o, f[5] == "true") != (f[6] == "true") {
			t.Fatalf("mismatch: %s", line)
		}
		key := strings.Join(f[:6], " ")
		if seen[key] {
			t.Fatal("duplicate model row", key)
		}
		seen[key] = true
	}
	if len(seen) != 432 {
		t.Fatalf("received %d distinct rows", len(seen))
	}
	t.Log("432 backend, target, acceleration, version and operation combinations agreed")
}

func TestVMDiagnostics(t *testing.T) {
	h := setupVM(t)
	backend := os.Getenv("BRANCHES_BACKEND")
	if backend == "" {
		backend = defaultBackend
	}
	p, ok := machineFor(backend)
	if !ok {
		t.Fatal(backend)
	}
	exe := "qemu-system-" + p.arch
	real, err := exec.LookPath(exe)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	wrapper := filepath.Join(dir, exe)
	t.Setenv("BRANCHES_TEST_QEMU", real)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\necho 'host CPU feature warning' >&2\nexec \"$BRANCHES_TEST_QEMU\" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	// step decodes the complete stderr stream as the documented metrics object.
	h.step(t, "main", 1, 42)
	before := h.call(t, 0, "head", "main").stdout
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\necho 'QEMU launch failed' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if r := h.call(t, 1, "turn", "--metrics", "main", stepCommand(1)); !strings.Contains(r.stderr, "QEMU launch failed") {
		t.Fatal(r)
	}
	if h.call(t, 0, "head", "main").stdout != before {
		t.Fatal("failed launch changed the branch")
	}
	// A host wrapper can override the CLI's RAM argument. Reject the observed
	// machine before issuing loadvm, leaving the reviewed generation intact.
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec \"$BRANCHES_TEST_QEMU\" \"$@\" -m 256M\n"), 0700); err != nil {
		t.Fatal(err)
	}
	r := h.call(t, 1, "turn", "main", stepCommand(1))
	if !strings.Contains(r.stderr, "incompatible VM") || !strings.Contains(r.stderr, "RAM 268435456 bytes") {
		t.Fatal("missing observed memory size", r)
	}
	if h.call(t, 0, "head", "main").stdout != before {
		t.Fatal("incompatible memory changed the branch")
	}
}

func TestCheckpointMemoryFormat(t *testing.T) {
	for _, backend := range []string{defaultBackend, "amd64-tcg", "amd64-kvm"} {
		for _, memory := range []int64{defaultMemoryMiB, 1024} {
			t.Run(fmt.Sprintf("%s-%d", backend, memory), func(t *testing.T) {
				dir := t.TempDir()
				db, err := openStore(dir, "test.qcow2")
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				saved := vmRuntime{backend: backend, version: "9.1.2", memoryMiB: memory}
				if err := saveRuntime(db, saved); err != nil {
					t.Fatal(err)
				}
				var version int
				if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
					t.Fatal(err)
				}
				wantVersion := 3
				if memory == defaultMemoryMiB {
					wantVersion = 2
					if backend == defaultBackend {
						wantVersion = 1
						saved.version = ""
					}
				}
				if version != wantVersion {
					t.Fatalf("schema %d, want %d", version, wantVersion)
				}
				reopened, err := openStore(dir, "")
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				got, err := loadRuntime(reopened)
				if err != nil || got != saved {
					t.Fatalf("got %+v, want %+v: %v", got, saved, err)
				}
			})
		}
	}
}

func TestMemoryConformance(t *testing.T) {
	if os.Getenv("BRANCHES_LEAN") == "" {
		t.Skip("set BRANCHES_LEAN=1 with Lean on PATH")
	}
	raw, err := exec.Command("lean", "-DwarningAsError=true", "--run", "formal/Memory.lean").CombinedOutput()
	if err != nil {
		t.Fatalf("Lean: %v\n%s", err, raw)
	}
	seen := make(map[[2]int64]bool)
	for _, row := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var mib, bytes int64
		var want bool
		if _, err := fmt.Sscan(row, &mib, &bytes, &want); err != nil {
			t.Fatal(row, err)
		}
		r := vmRuntime{backend: defaultBackend, memoryMiB: mib}
		o := observedVM{arch: "aarch64", version: "9.1.2", baseMemory: bytes}
		key := [2]int64{mib, bytes}
		if seen[key] || r.accepts(o, true) != want {
			t.Fatal(row)
		}
		seen[key] = true
	}
	if len(seen) != 56 {
		t.Fatalf("got %d memory comparisons", len(seen))
	}
}
