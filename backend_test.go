package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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
	type series struct {
		h            harness
		guest, total []float64
	}
	guest := os.Getenv("BRANCHES_GUEST")
	if guest == "" {
		t.Fatal("set BRANCHES_GUEST to an amd64 guest")
	}
	var arms [2]series
	names := []string{"amd64-tcg", "amd64-kvm"}
	for i, name := range names {
		arms[i].h = setupVMFor(t, guest, name)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(make([]byte, 4<<20)))
	cmd := stepCommand(1) + "; dd if=/dev/zero bs=65536 count=64 2>/dev/null | sha256sum"
	for pair := 0; pair < n; pair++ {
		for j := 0; j < 2; j++ {
			i := (j + pair) % 2
			s := &arms[i]
			start := time.Now()
			r := s.h.call(t, 0, "turn", "--metrics", "main", cmd)
			total := millis(start)
			var m turnResult
			if err := json.Unmarshal([]byte(r.stderr), &m); err != nil || !m.Committed || m.Receipt == nil || r.stdout != fmt.Sprintf("%d\n%s  -", 42+pair, digest) {
				t.Fatalf("%s invalid result: %+v", names[i], r)
			}
			s.guest = append(s.guest, m.GuestMS)
			s.total = append(s.total, total)
		}
	}
	for i, s := range arms {
		s.h.step(t, "main", 0, 41+n)
		g50, g95 := quantiles(s.guest)
		t50, t95 := quantiles(s.total)
		t.Logf("%s pairs=%d init_ms=%.2f guest_ms_p50=%.2f guest_ms_p95=%.2f cli_ms_p50=%.2f cli_ms_p95=%.2f", names[i], n, s.h.initMS, g50, g95, t50, t95)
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
		r := vmRuntime{backend: f[0], version: version(f[1])}
		o := observedVM{arch: f[2], kvm: f[3] == "true", version: version(f[4])}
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
