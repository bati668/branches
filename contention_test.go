package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const loadCalls = 4
const busyDiagnostic = "branches: all execution slots are busy; retry later"

var capacityRejection = errors.New("worker capacity rejected this attempt")

func loadTurn(h harness, name string, expected int, wait string) error {
	args := []string{"turn", "--metrics"}
	if wait != "" {
		args = append(args, "--wait", wait)
	}
	result := h.invoke(append(args, name, stepCommand(1))...)
	if result.code == 1 && result.stderr == busyDiagnostic {
		return capacityRejection
	}
	var metrics turnResult
	if result.code != 0 || result.stdout != strconv.Itoa(expected) || json.Unmarshal([]byte(result.stderr), &metrics) != nil || !metrics.Committed || metrics.Receipt == nil {
		return fmt.Errorf("%s turn returned %+v", name, result)
	}
	return nil
}

func loadSession(h harness, name string, gap time.Duration, wait string) (err error) {
	args := []string{"session"}
	if wait != "" {
		args = append(args, "--wait", wait)
	}
	cmd := h.command(append(args, name)...)
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	// Close input before Wait so a protocol error can never strand the VM.
	results := 0
	defer func() {
		in.Close()
		processErr := cmd.Wait()
		if results == 0 && processErr != nil && strings.TrimSpace(diagnostic.String()) == busyDiagnostic {
			err = capacityRejection
		} else if processErr != nil {
			err = fmt.Errorf("%s: %w (%s), protocol error %v", name, processErr, diagnostic.String(), err)
		}
	}()
	enc, dec := json.NewEncoder(in), json.NewDecoder(out)
	for i := 0; i < loadCalls; i++ {
		if i > 0 {
			time.Sleep(gap)
		}
		if err := enc.Encode(map[string]string{"op": "exec", "command": stepCommand(1)}); err != nil {
			return err
		}
		var reply sessionReply
		if err := dec.Decode(&reply); err != nil {
			return err
		}
		results++
		output, err := base64.StdEncoding.DecodeString(reply.Output)
		if err != nil || reply.Event != "result" || reply.Status != 0 || string(output) != fmt.Sprintf("%d\n", 42+i) {
			return fmt.Errorf("%s result %d: %+v", name, i, reply)
		}
	}
	if err := enc.Encode(map[string]string{"op": "commit"}); err != nil {
		return err
	}
	var commit sessionReply
	if err := dec.Decode(&commit); err != nil {
		return err
	}
	if commit.Event != "committed" || commit.Receipt == "" {
		return fmt.Errorf("%s missing commit", name)
	}
	return nil
}

type loadTask struct {
	ms         float64
	rejections int
	err        error
}

func runLoadTask(h harness, name, mode, wait string, gap time.Duration, start time.Time) (result loadTask) {
	defer func() { result.ms = millis(start) }()
	retry := func(f func() error) error {
		for {
			err := f()
			if !errors.Is(err, capacityRejection) || time.Since(start) > time.Minute {
				return err
			}
			result.rejections++
			time.Sleep(50 * time.Millisecond)
		}
	}
	if mode == "session" {
		result.err = retry(func() error { return loadSession(h, name, gap, wait) })
		return
	}
	for i := 0; i < loadCalls; i++ {
		if i > 0 {
			time.Sleep(gap)
		}
		result.err = retry(func() error { return loadTurn(h, name, 42+i, wait) })
		if result.err != nil {
			break
		}
	}
	return
}

// Count only QEMU descendants of this test process. The host may run other VMs.
func qemuRSS() (int, error) {
	data, err := exec.Command("ps", "-axo", "pid=,ppid=,rss=,comm=").Output()
	if err != nil {
		return 0, fmt.Errorf("reading process RSS: %w", err)
	}
	type proc struct {
		parent, rss int
		qemu        bool
	}
	processes := map[int]proc{}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		parent, e2 := strconv.Atoi(f[1])
		rss, e3 := strconv.Atoi(f[2])
		if e1 != nil || e2 != nil || e3 != nil {
			return 0, fmt.Errorf("invalid ps row %q", line)
		}
		name := filepath.Base(strings.Join(f[3:], " "))
		// Linux comm can truncate the executable name to 15 bytes.
		qemu := name == "qemu-system-aarch64" || name == "qemu-system-x86_64" ||
			(runtime.GOOS == "linux" && (name == "qemu-system-aar" || name == "qemu-system-x86"))
		processes[pid] = proc{parent, rss, qemu}
	}
	total := 0
	for _, p := range processes {
		if !p.qemu {
			continue
		}
		for pid := p.parent; pid > 1; pid = processes[pid].parent {
			if pid == os.Getpid() {
				total += p.rss
				break
			}
		}
	}
	return total, nil
}

type loadSeries struct {
	tasks, batch, rejections []float64
	totalMS                  float64
	peakKiB                  int
}

func loadBatch(t *testing.T, h harness, s *loadSeries, mode, wait string, gap time.Duration) {
	t.Helper()
	names := []string{"load-a", "load-b", "load-c", "load-d"}
	h.call(t, 0, append([]string{"fork", "main"}, names...)...)
	done := make(chan loadTask, len(names))
	gate := make(chan struct{})
	var start time.Time
	for _, name := range names {
		go func() { <-gate; done <- runLoadTask(h, name, mode, wait, gap, start) }()
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	start = time.Now()
	close(gate)
	var failures []error
	var peak, rejected int
	var last float64
	for i := 0; i < len(names); {
		select {
		case r := <-done:
			i++
			last = max(last, r.ms)
			s.tasks = append(s.tasks, r.ms)
			rejected += r.rejections
			if r.err != nil {
				failures = append(failures, r.err)
			}
		case <-tick.C:
			rss, err := qemuRSS()
			if err != nil {
				tick.Stop()
				failures = append(failures, err)
			}
			peak = max(peak, rss)
		}
	}
	if len(failures) > 0 {
		t.Fatal(errors.Join(failures...))
	}
	if peak == 0 {
		t.Fatal("sampler did not observe a QEMU process")
	}
	s.batch = append(s.batch, last)
	s.totalMS += last
	s.rejections = append(s.rejections, float64(rejected))
	s.peakKiB = max(s.peakKiB, peak)
	for _, name := range names {
		h.step(t, name, 0, 45)
	}
	h.call(t, 0, append([]string{"drop"}, names...)...)
	h.call(t, 0, "gc")
}

func TestWorkerContention(t *testing.T) {
	text := os.Getenv("BRANCHES_LOAD_PAIRS")
	if text == "" {
		t.Skip("set BRANCHES_LOAD_PAIRS to measure four branches sharing two slots")
	}
	pairs, err := strconv.Atoi(text)
	if err != nil || pairs < 1 {
		t.Fatal("invalid pair count")
	}
	gaps := os.Getenv("BRANCHES_LOAD_GAPS")
	if gaps == "" {
		gaps = "0s,250ms,750ms,1500ms"
	}
	h := setupVM(t)
	wait := os.Getenv("BRANCHES_LOAD_WAIT")
	for _, value := range strings.Split(gaps, ",") {
		gap, err := time.ParseDuration(value)
		if err != nil || gap < 0 {
			t.Fatalf("invalid gap %q", value)
		}
		series := map[string]*loadSeries{"turn": {}, "session": {}}
		for i := 0; i < pairs; i++ {
			modes := []string{"turn", "session"}
			if i%2 == 1 {
				modes[0], modes[1] = modes[1], modes[0]
			}
			for _, mode := range modes {
				loadBatch(t, h, series[mode], mode, wait, gap)
			}
		}
		for _, mode := range []string{"turn", "session"} {
			s := series[mode]
			batch50, _ := quantiles(s.batch)
			_, task95 := quantiles(s.tasks)
			reject50, _ := quantiles(s.rejections)
			t.Logf("gap=%s mode=%s pairs=%d batch_p50_ms=%.2f task_p95_ms=%.2f tasks_per_s=%.3f rejected_per_batch_p50=%.0f sampled_peak_qemu_MiB=%.1f", gap, mode, pairs, batch50, task95, float64(len(s.tasks))*1000/s.totalMS, reject50, float64(s.peakKiB)/1024)
		}
	}
}
