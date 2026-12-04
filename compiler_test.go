package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bati668/branches/client"
)

// Exercise both the Go command and the subprocess launched by upstream TestInlining.
func TestGoCompilerCheckpoint(t *testing.T) {
	guest := os.Getenv("BRANCHES_GO_GUEST")
	if guest == "" {
		t.Skip("set BRANCHES_GO_GUEST and BRANCHES_XXHASH_REPO to exercise a Go guest")
	}
	repo := os.Getenv("BRANCHES_XXHASH_REPO")
	if repo == "" {
		t.Fatal("set BRANCHES_XXHASH_REPO to a checkout containing the fixture commit")
	}
	backend := os.Getenv("BRANCHES_BACKEND")
	if backend == "" {
		backend = defaultBackend
	}
	root := t.TempDir()
	archive := filepath.Join(root, "xxhash.tar")
	h := harness{bin: filepath.Join(root, "branches"), dir: filepath.Join(root, "store")}
	if out, err := exec.Command("git", "-C", repo, "archive", "--output="+archive, "998dce232f17418a7a5721ecf87ca714025a3243").CombinedOutput(); err != nil {
		t.Fatalf("archive pinned source: %s %v", out, err)
	}
	if out, err := exec.Command("go", "build", "-o", h.bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %s %v", out, err)
	}
	h.call(t, 0, "--timeout", "120", "init", "--backend", backend, "--kernel", filepath.Join(guest, "Image"),
		"--initrd", filepath.Join(guest, "initrd.gz"), "--workspace-tar", archive, "--memory-mib", "1024", "--export-transport", "virtio")
	var info struct {
		Memory int64 `json:"memory_mib"`
	}
	if err := json.Unmarshal([]byte(h.call(t, 0, "info").stdout), &info); err != nil || info.Memory != 1024 {
		t.Fatal(info, err)
	}

	const suite = "go test -count=1 -v ."
	fullPass := func(out string) bool {
		return strings.Contains(out, "--- PASS: TestInlining") && strings.Contains(out, "\nPASS\n")
	}
	// Use the same uncached test invocation and durable turn both times. Only
	// the second turn starts with the compiler's disk cache in its checkpoint.
	for _, cache := range []string{"cold", "warm"} {
		start := time.Now()
		result := h.invoke("--timeout", "540", "turn", "main", "go version && "+suite)
		if result.code != 0 || !strings.Contains(result.stdout, goGuestVersion+" linux/") || !fullPass(result.stdout) {
			t.Fatalf("%s build exited %d: %s\n%s", cache, result.code, result.stderr, result.stdout)
		}
		t.Logf("backend=%s guest_go=%s cache=%s build_test_and_checkpoint_ms=%.2f", backend, goGuestVersion, cache, millis(start))
		h.call(t, 0, "gc")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c := client.Client{Binary: h.bin, Store: h.dir}
	if err := c.Fork(ctx, "main", "candidate", "control"); err != nil {
		t.Fatal(err)
	}
	const spec = `cat > seeded_sum_test.go <<'EOF'
package xxhash
import "testing"
func TestSeededSum(t *testing.T) {
	if got := Sum64WithSeed(nil, 123); got != 0xe0db84de91f3e198 { t.Fatalf("seed ignored: %x", got) }
}
EOF`
	const bad = `cat > seeded_sum.go <<'EOF'
package xxhash
func Sum64WithSeed(p []byte, seed uint64) uint64 { return Sum64(p) }
EOF`
	const good = `cat > seeded_sum.go <<'EOF'
package xxhash
func Sum64WithSeed(p []byte, seed uint64) uint64 {
	d := NewWithSeed(seed)
	d.Write(p)
	return d.Sum64()
}
EOF`
	// Measure the first passing edit from the same warmed compiler checkpoint.
	// Both modes run the upstream suite and the new known-answer test.
	for _, parallel := range []int{1, 2} {
		if err := c.Fork(ctx, "main", "race-fix"); err != nil {
			t.Fatal(err)
		}
		at := h.call(t, 0, "head", "race-fix").stdout
		start := time.Now()
		win, err := c.Race(ctx, "race-fix", at, spec+"\n"+suite, parallel, bad, good)
		elapsed := millis(start)
		if err != nil || win.Candidate != 2 || win.Receipt != h.call(t, 0, "head", "race-fix").stdout {
			t.Fatalf("xxhash race parallel=%d: %+v %v", parallel, win, err)
		}
		t.Logf("xxhash first passing fix parallel=%d elapsed_ms=%.2f", parallel, elapsed)
		if err := c.Drop(ctx, "race-fix"); err != nil {
			t.Fatal(err)
		}
		h.call(t, 0, "gc")
	}
	start := time.Now()
	review, err := c.Review(ctx, "candidate", func(s *client.Session) error {
		out, err := s.Trial(spec + "\n" + bad + "\n" + suite)
		var failure *client.CommandError
		if !errors.As(err, &failure) || failure.Status != 1 || !strings.Contains(string(out), "seed ignored:") {
			return fmt.Errorf("unexpected bad candidate result: %s %v", out, err)
		}
		out, err = s.Exec("set -e\ntest ! -e seeded_sum.go && test ! -e seeded_sum_test.go\n" + spec + "\n" + good + "\n" + suite)
		if err != nil || !fullPass(string(out)) || !strings.Contains(string(out), "--- PASS: TestSeededSum") {
			return fmt.Errorf("candidate build and test: %s %v", out, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("warm_failed_trial_successful_edit_and_checkpoint_ms=%.2f", millis(start))
	accepted, err := c.Adopt(ctx, "main", review)
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "accepted.tar.gz")
	start = time.Now()
	if err := c.Export(ctx, client.Review{Branch: "main", Receipt: accepted}, bundle); err != nil {
		t.Fatal(err)
	}
	t.Logf("accepted_workspace_export_ms=%.2f", millis(start))
	// This archive contains only the pinned upstream fixture and two known
	// test-owned edits. Rebuild it independently in a fresh host directory.
	host := filepath.Join(root, "host-review")
	if err := os.Mkdir(host, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("tar", "-xzf", bundle, "-C", host).CombinedOutput(); err != nil {
		t.Fatalf("unpack fixture: %v: %s", err, out)
	}
	runHost := exec.CommandContext(ctx, "go", "test", "-count=1", "-v", ".")
	runHost.Dir = host
	runHost.Env = append(os.Environ(), "GOPROXY=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0", "GOWORK=off")
	out, err := runHost.CombinedOutput()
	if err != nil || !fullPass(string(out)) || !strings.Contains(string(out), "--- PASS: TestSeededSum") {
		t.Fatalf("host rebuild of exported review: %s %v", out, err)
	}
	if got := h.call(t, 0, "head", "main").stdout; got != accepted {
		t.Fatalf("export changed head: %s", got)
	}
	if err := c.Evaluate(ctx, "main", func(s *client.Session) error {
		out, err := s.Exec(suite)
		if err != nil || !fullPass(string(out)) || !strings.Contains(string(out), "--- PASS: TestSeededSum") {
			return fmt.Errorf("adopted source: %s %v", out, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.Evaluate(ctx, "control", func(s *client.Session) error {
		_, err := s.Exec("test ! -e seeded_sum.go && test ! -e seeded_sum_test.go")
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
