package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bati668/branches/client"
)

func TestRaceConformance(t *testing.T) {
	if os.Getenv("BRANCHES_LEAN") != "1" {
		t.Skip("set BRANCHES_LEAN=1 with Lean on PATH")
	}
	raw, err := exec.Command("lean", "-DwarningAsError=true", "--run", "formal/Race.lean").CombinedOutput()
	if err != nil {
		t.Fatalf("Lean: %v\n%s", err, raw)
	}
	traces := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(traces) != 256 {
		t.Fatalf("expected 256 traces, got %d", len(traces))
	}
	for _, trace := range traces {
		var gate raceGate
		for _, event := range strings.Fields(trace) {
			var input, state, granted int64
			if _, err := fmt.Sscanf(event, "%d,%d,%d", &input, &state, &granted); err != nil {
				t.Fatal(err)
			}
			if gate.reserve(input) != (granted == 1) || gate.decision.Load() != state {
				t.Fatalf("gate disagrees at %s in %s", event, trace)
			}
		}
	}
}

func TestRaceConcurrentPasses(t *testing.T) {
	var gate raceGate
	var grants atomic.Int64
	var group sync.WaitGroup
	start := make(chan struct{})
	for i := range 64 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			if gate.reserve(int64(i + 1)) {
				grants.Add(1)
			}
		}()
	}
	close(start)
	group.Wait()
	if grants.Load() != 1 {
		t.Fatalf("%d candidates reserved publication", grants.Load())
	}
}

func TestSpeculativeRace(t *testing.T) {
	h := setupVM(t)
	sdk := client.Client{Binary: h.bin, Store: h.dir}
	head := func(name string) string { return h.call(t, 0, "head", name).stdout }
	h.call(t, 0, "fork", "main", "review")
	at := head("review")
	images := h.images(t)
	rejected := h.call(t, 1, "race", "--test", "grep accepted note", "review", "echo bad > note", "exit 8")
	if !strings.Contains(rejected.stderr, "candidate 2 edit exited 8") || head("review") != at || h.images(t) != images {
		t.Fatalf("all-rejected batch: %+v", rejected)
	}

	// A blocked candidate can only finish by cancellation or by the batch timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := time.Now()
	win, err := sdk.Race(ctx, "review", at, "grep -qx accepted note", 2,
		"echo loser > discarded; echo 99 > request; cat reply; sleep 60",
		"echo 1 > request; cat reply; echo accepted > note")
	if err != nil || win.Candidate != 2 || win.Receipt != head("review") || win.Receipt == at {
		t.Fatalf("winning review: %+v %v", win, err)
	}
	t.Logf("two-worker commit with a 60s losing guest: %.2f ms", millis(start))
	h.waitSlots(t, 0)
	if strings.Count(h.images(t), ",") != strings.Count(images, ",")+1 {
		t.Fatal("private images survived winner publication")
	}
	if _, err := sdk.Adopt(ctx, "main", win.Review); err != nil {
		t.Fatal(err)
	}
	h.call(t, 0, "turn", "main", "test ! -e discarded && grep -qx accepted note")
	h.step(t, "main", 0, 42)
	h.call(t, 1, "race", "--at", at, "--test", "true", "review", "true")

	// Replace the target while its test is running. Publication must compare
	// the original identity/revision even if the name becomes available again.
	h.call(t, 0, "fork", "main", "moving")
	moving := make(chan outcome, 1)
	go func() { moving <- h.invoke("race", "--test", "sleep 1", "moving", "true") }()
	h.waitSlots(t, 1)
	h.call(t, 0, "drop", "moving")
	h.call(t, 0, "fork", "main", "moving")
	replacement := head("moving")
	if r := <-moving; r.code != 1 || !strings.Contains(r.stderr, "branch changed") || head("moving") != replacement {
		t.Fatalf("stale parent: %+v", r)
	}

	// Wait for both leases before interrupting the CLI. Its response is a join
	// point for worker cleanup, even with both guests blocked on their commands.
	images = h.images(t)
	cmd := h.command("race", "--test", "true", "moving", "sleep 60", "sleep 60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h.waitSlots(t, 2)
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("interrupted race reported success")
	}
	h.waitSlots(t, 0)
	if head("moving") != replacement || h.images(t) != images {
		t.Fatal("interrupt left durable changes or private images")
	}
}

func TestRaceLatency(t *testing.T) {
	h := setupVM(t)
	times := [2][]float64{}
	for pair := range 3 {
		for offset := range 2 {
			mode := (pair + offset) % 2
			branch := fmt.Sprintf("try-%d-%d", pair, mode)
			h.call(t, 0, "fork", "main", branch)
			start := time.Now()
			r := h.call(t, 0, "race", "--parallel", strconv.Itoa(mode+1), "--test", "grep -qx ok note",
				branch, "sleep 1; echo bad > note", "echo ok > note")
			times[mode] = append(times[mode], millis(start))
			var win client.RaceResult
			if json.Unmarshal([]byte(r.stdout), &win) != nil || win.Candidate != 2 || win.Receipt != h.call(t, 0, "head", branch).stdout {
				t.Fatalf("wrong winner: %+v", r)
			}
			h.call(t, 0, "drop", branch)
			h.call(t, 0, "gc")
		}
	}
	s, _ := quantiles(times[0])
	p, _ := quantiles(times[1])
	t.Logf("three paired races, slow rejected edit sleeps 1s: serial p50 %.2f ms, two workers p50 %.2f ms", s, p)
}
