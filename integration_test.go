package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const counter = `mkfifo request reply
(n=41; while :; do read delta < request; n=$((n+delta)); echo "$n" > reply; done) </dev/null >/dev/null 2>&1 &
echo base > note`

type harness struct {
	bin, dir string
	initMS   float64
}
type outcome struct {
	stdout, stderr string
	code           int
}

func (h harness) command(args ...string) *exec.Cmd {
	return exec.Command(h.bin, append([]string{"--store", h.dir}, args...)...)
}
func (h harness) invoke(args ...string) outcome {
	cmd := h.command(args...)
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err := cmd.Run()
	code := 0
	if err != nil {
		code = -1
		if e, ok := err.(*exec.ExitError); ok {
			code = e.ExitCode()
		} else {
			fmt.Fprint(&errOut, err)
		}
	}
	return outcome{strings.TrimSpace(out.String()), strings.TrimSpace(errOut.String()), code}
}
func (h harness) call(t *testing.T, code int, args ...string) outcome {
	t.Helper()
	r := h.invoke(args...)
	if r.code != code {
		t.Fatalf("%s returned %d; expected %d: %s", args[0], r.code, code, r.stderr)
	}
	return r
}
func setupVM(t *testing.T) harness {
	t.Helper()
	guest := os.Getenv("BRANCHES_GUEST")
	if guest == "" {
		t.Skip("set BRANCHES_GUEST to exercise QEMU")
	}
	backend := os.Getenv("BRANCHES_BACKEND")
	if backend == "" {
		backend = defaultBackend
	}
	return setupVMFor(t, guest, backend)
}

func setupVMFor(t *testing.T, guest, backend string) harness {
	t.Helper()
	dir := t.TempDir()
	h := harness{bin: filepath.Join(dir, "branches"), dir: filepath.Join(dir, "store")}
	if b, err := exec.Command("go", "build", "-o", h.bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, b)
	}
	start := time.Now()
	h.call(t, 0, "init", "--backend", backend, "--kernel", filepath.Join(guest, "Image"), "--initrd", filepath.Join(guest, "initrd.gz"), "--max-active", "2")
	h.initMS = millis(start)
	h.call(t, 0, "turn", "main", counter)
	return h
}
func stepCommand(n int) string { return fmt.Sprintf("echo %d > request; cat reply", n) }
func (h harness) step(t *testing.T, name string, n, want int) turnResult {
	t.Helper()
	r := h.call(t, 0, "turn", "--metrics", name, stepCommand(n))
	var m turnResult
	if err := json.Unmarshal([]byte(r.stderr), &m); err != nil || m.Receipt == nil || !m.Committed || r.stdout != strconv.Itoa(want) {
		t.Fatalf("bad step: %+v", r)
	}
	return m
}
func (h harness) images(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if imageName.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return strings.Join(names, ",")
}
func (h harness) waitSlots(t *testing.T, n int) {
	t.Helper()
	end := time.Now().Add(6 * time.Second)
	for time.Now().Before(end) {
		busy := 0
		for i := 0; i < 2; i++ {
			l, err := lockFile(filepath.Join(h.dir, "locks", fmt.Sprintf("slot-%d", i)), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == syscall.EWOULDBLOCK {
				busy++
			} else if err != nil {
				t.Fatal(err)
			} else {
				l.Close()
			}
		}
		if busy == n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected %d busy slots", n)
}
func two(h harness, a, b []string) (outcome, outcome) {
	c := make(chan outcome, 1)
	go func() { c <- h.invoke(a...) }()
	second := h.invoke(b...)
	return <-c, second
}
func TestVMLifecycle(t *testing.T) {
	h := setupVM(t)
	before := h.images(t)
	args := []string{"fork", "main"}
	for i := 0; i < 1000; i++ {
		args = append(args, fmt.Sprintf("child-%d", i))
	}
	start := time.Now()
	forkBatch := h.call(t, 0, args...)
	t.Logf("initial checkpoint %.2f ms, fork CLI %.2f ms: %s", h.initMS, millis(start), forkBatch.stdout)
	if before != h.images(t) {
		t.Fatal("fork allocated images")
	}
	h.call(t, 1, "fork", "main", "unused", "child-0")
	if strings.Contains(h.call(t, 0, "list").stdout, "unused\t") {
		t.Fatal("failed batch partially committed")
	}
	left, right := two(h, []string{"turn", "child-0", stepCommand(1)}, []string{"turn", "child-1", stepCommand(9)})
	if left.code != 0 || right.code != 0 || left.stdout != "42" || right.stdout != "50" {
		t.Fatalf("forked processes: %+v %+v", left, right)
	}
	h.step(t, "child-0", 1, 43)
	h.step(t, "main", 0, 41)
	h.call(t, 0, "turn", "child-0", "echo left > note")
	h.call(t, 7, "turn", "child-1", "echo lost > note; exit 7")
	if h.call(t, 0, "turn", "child-1", "cat note").stdout != "base" {
		t.Fatal("sibling write or rollback leaked")
	}
	cmd := []string{"turn", "child-2", "sleep 1; " + stepCommand(1)}
	a, b := two(h, cmd, cmd)
	if a.code+b.code != 1 || !strings.Contains(a.stderr+b.stderr, "branch changed") {
		t.Fatalf("turn race: %+v %+v", a, b)
	}
	h.step(t, "child-2", 0, 42)
	hold := make(chan outcome, 2)
	for _, name := range []string{"child-0", "child-1"} {
		go func(n string) { hold <- h.invoke("turn", n, "sleep 2") }(name)
	}
	h.waitSlots(t, 2)
	if !strings.Contains(h.call(t, 1, "turn", "main", "true").stderr, "slots are busy") {
		t.Fatal("slot limit ignored")
	}
	h.call(t, 0, "fork", "main", "dormant")
	for i := 0; i < 2; i++ {
		if r := <-hold; r.code != 0 {
			t.Fatal(r)
		}
	}
	caller := h.command("turn", "child-0", "sleep 20")
	if err := caller.Start(); err != nil {
		t.Fatal(err)
	}
	h.waitSlots(t, 1)
	time.Sleep(300 * time.Millisecond)
	if err := caller.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	caller.Wait()
	h.waitSlots(t, 0)
	h.step(t, "child-0", 0, 43)
	h.call(t, 0, "drop", "child-0")
	h.call(t, 1, "turn", "child-0", "true")
	h.call(t, 0, "gc")
	h.step(t, "dormant", 0, 41)
	h.call(t, 0, "fork", "main", "fast", "thorough")
	stale := *h.step(t, "fast", 1, 42).Receipt
	fast := *h.step(t, "fast", 1, 43).Receipt
	thorough := *h.step(t, "thorough", 9, 50).Receipt
	parent := h.call(t, 0, "head", "main").stdout
	h.call(t, 1, "adopt", "main", "fast", "--at", stale)
	if parent != h.call(t, 0, "head", "main").stdout {
		t.Fatal("stale review changed parent")
	}
	before = h.images(t)
	a, b = two(h, []string{"adopt", "main", "fast", "--at", fast}, []string{"adopt", "main", "thorough", "--at", thorough})
	if a.code+b.code != 1 || before != h.images(t) {
		t.Fatalf("adoption race: %+v %+v", a, b)
	}
	winner := 43
	if b.code == 0 {
		winner = 50
	}
	h.call(t, 0, "drop", "fast", "thorough")
	h.call(t, 0, "gc")
	h.step(t, "main", 0, winner)
	h.call(t, 0, "fork", "main", "base")
	h.call(t, 0, "fork", "base", "orphan")
	orphan := *h.step(t, "orphan", 1, winner+1).Receipt
	h.call(t, 0, "drop", "base")
	h.call(t, 0, "fork", "main", "base")
	h.call(t, 1, "adopt", "base", "orphan", "--at", orphan)
	if samples := os.Getenv("BRANCHES_SAMPLES"); samples != "" {
		n, err := strconv.Atoi(samples)
		if err != nil || n < 1 || n > 997 {
			t.Fatal("expected 1..997 samples")
		}
		var response, total []float64
		for i := 0; i < n; i++ {
			m := h.step(t, fmt.Sprintf("child-%d", i+3), 1, 42)
			response = append(response, m.GuestMS)
			total = append(total, m.TotalMS)
		}
		r50, r95 := quantiles(response)
		t50, t95 := quantiles(total)
		t.Logf("%d resumed branches: guest p50/p95 %.2f/%.2f ms; committed turn %.2f/%.2f ms", n, r50, r95, t50, t95)
	}

}

func quantiles(values []float64) (float64, float64) {
	sort.Float64s(values)
	return values[int(math.Ceil(float64(len(values))*.5))-1], values[int(math.Ceil(float64(len(values))*.95))-1]
}
func TestSelectionCost(t *testing.T) {
	text := os.Getenv("BRANCHES_SAMPLES")
	if text == "" {
		t.Skip("set BRANCHES_SAMPLES to measure selection cost")
	}
	count, err := strconv.Atoi(text)
	if err != nil || count < 1 {
		t.Fatal("invalid BRANCHES_SAMPLES")
	}
	h := setupVM(t)
	work := `echo 7 > request; cat reply > count; dd if=/dev/zero bs=65536 count=64 2>/dev/null | sha256sum > digest; test "$(cat count)" = 48`
	var adoption, replay []float64
	for i := 0; i < count; i++ {
		h.call(t, 0, "fork", "main", "selected", "replayed")
		h.call(t, 0, "fork", "selected", "candidate")
		result := h.call(t, 0, "turn", "--metrics", "candidate", work)
		var m turnResult
		if err := json.Unmarshal([]byte(result.stderr), &m); err != nil || m.Receipt == nil {
			t.Fatal(result)
		}
		adoptArgs := []string{"adopt", "selected", "candidate", "--at", *m.Receipt}
		replayArgs := []string{"turn", "replayed", work}
		arms := [][]string{adoptArgs, replayArgs}
		if i%2 == 1 {
			arms[0], arms[1] = arms[1], arms[0]
		}
		for _, args := range arms {
			start := time.Now()
			h.call(t, 0, args...)
			ms := millis(start)
			if args[0] == "adopt" {
				adoption = append(adoption, ms)
			} else {
				replay = append(replay, ms)
			}
		}
		observe := stepCommand(0) + "; cat digest"
		s := h.call(t, 0, "turn", "selected", observe).stdout
		if !strings.HasPrefix(s, "48\n") || s != h.call(t, 0, "turn", "replayed", observe).stdout {
			t.Fatal("final state mismatch")
		}
		h.call(t, 0, "drop", "candidate", "replayed", "selected")
		h.call(t, 0, "gc")
	}
	a50, a95 := quantiles(adoption)
	r50, r95 := quantiles(replay)
	t.Logf("%d CLI pairs: adopt p50/p95 %.2f/%.2f ms; replay %.2f/%.2f ms", count, a50, a95, r50, r95)
}
