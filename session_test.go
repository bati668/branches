package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSessionConformance(t *testing.T) {
	if os.Getenv("BRANCHES_LEAN") == "" {
		t.Skip("set BRANCHES_LEAN=1 with the pinned Lean on PATH")
	}
	raw, err := exec.Command("lean", "-DwarningAsError=true", "--run", "formal/Session.lean").CombinedOutput()
	if err != nil {
		t.Fatalf("Lean: %v\n%s", err, raw)
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 || sessionStep(sessionState(f[0]), f[1]) != sessionState(f[2]) {
			t.Fatalf("Go disagrees: %s", line)
		}
		seen[f[0]+":"+f[1]] = true
	}
	if len(seen) != 20 {
		t.Fatal("missing model transitions")
	}
	t.Log("20 session transitions agreed")
}

// Give the worker a valid guest result but make QEMU reject restoration.
// A caller must not see provisional bytes as the result of an isolated trial.
func TestTrialRestoreFailure(t *testing.T) {
	serial, guest := net.Pipe()
	defer serial.Close()
	defer guest.Close()
	if err := serial.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		line, err := bufio.NewReader(guest).ReadString('\n')
		if err == nil {
			token, _, _ := strings.Cut(line, " ")
			_, err = fmt.Fprintf(guest, "AB_RESULT %s 0 b2s=\n", token)
		}
		done <- err
	}()
	replies := strings.NewReader(`{"return":{}} {"return":"fixture: failed to restore checkpoint"}`)
	var sent bytes.Buffer
	v := vm{serial: serial, lines: bufio.NewScanner(serial), enc: json.NewEncoder(&sent), dec: json.NewDecoder(replies)}
	_, data, err := v.trial("echo ok", false)
	if err == nil || !strings.Contains(err.Error(), "failed to restore") || data != nil || v.pausedAtCheckpoint {
		t.Fatalf("failed restore returned output or a usable checkpoint: %q %v", data, err)
	}
	if !strings.Contains(sent.String(), "loadvm branch") {
		t.Fatal("missing restore request")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type sessionReply struct {
	Event   string `json:"event"`
	Status  int    `json:"status"`
	Output  string `json:"output_b64"`
	Receipt string `json:"receipt"`
}
type sessionClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	enc    *json.Encoder
	dec    *json.Decoder
	stderr bytes.Buffer
}

func startSession(t *testing.T, h harness, name string, seconds int) *sessionClient {
	t.Helper()
	c := &sessionClient{cmd: h.command("--timeout", strconv.Itoa(seconds), "session", name)}
	var err error
	c.stdin, err = c.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := c.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	c.cmd.Stderr = &c.stderr
	c.enc = json.NewEncoder(c.stdin)
	c.dec = json.NewDecoder(stdout)
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c.stdin.Close()
		if c.cmd.ProcessState == nil {
			c.cmd.Process.Kill()
			c.cmd.Wait()
		}
	})
	return c
}
func (c *sessionClient) send(t *testing.T, op string, commands ...string) {
	t.Helper()
	r := map[string]string{"op": op}
	if len(commands) > 0 {
		r["command"] = commands[0]
	}
	if err := c.enc.Encode(r); err != nil {
		t.Fatal(err)
	}
}
func (c *sessionClient) reply(t *testing.T) sessionReply {
	t.Helper()
	var r sessionReply
	if err := c.dec.Decode(&r); err != nil {
		t.Fatalf("reading session reply: %v", err)
	}
	return r
}
func (c *sessionClient) exec(t *testing.T, command, want string, status int) {
	t.Helper()
	c.check(t, "exec", command, want, status)
}
func (c *sessionClient) check(t *testing.T, op, command, want string, status int) {
	t.Helper()
	c.send(t, op, command)
	r := c.reply(t)
	data, err := base64.StdEncoding.DecodeString(r.Output)
	if err != nil || r.Event != "result" || r.Receipt != "" || r.Status != status || string(data) != want {
		t.Fatalf("unexpected result: %+v (%q)", r, data)
	}
}

func TestSessionTrials(t *testing.T) {
	h := setupVM(t)
	h.call(t, 0, "fork", "main", "candidate")
	original := h.call(t, 0, "head", "candidate").stdout
	images := h.images(t)
	c := startSession(t, h, "candidate", 30)
	c.check(t, "trial", "echo bad > note; "+stepCommand(8)+"; exit 17", "49\n", 17)
	c.check(t, "trial", "cat note; "+stepCommand(0), "base\n41\n", 0)
	c.send(t, "commit")
	c.wait(t, 1)
	if !strings.Contains(c.stderr.String(), "empty session") || h.images(t) != images || h.call(t, 0, "head", "candidate").stdout != original {
		t.Fatal("trial-only commit changed the store or reported the wrong outcome")
	}

	c = startSession(t, h, "candidate", 30)
	c.exec(t, "echo prepared > note; "+stepCommand(1), "42\n", 0)
	c.check(t, "trial", "echo trial > note; "+stepCommand(8)+"; exit 7", "50\n", 7)
	c.check(t, "trial", "cat note; "+stepCommand(5), "prepared\n47\n", 0)
	c.exec(t, "cat note; "+stepCommand(1), "prepared\n43\n", 0)
	c.check(t, "trial", "rm note; "+stepCommand(9), "52\n", 0)
	if h.call(t, 0, "head", "candidate").stdout != original {
		t.Fatal("trial advanced the candidate before commit")
	}
	c.send(t, "commit")
	receipt := c.reply(t).Receipt
	c.wait(t, 0)
	h.call(t, 0, "adopt", "main", "candidate", "--at", receipt)
	h.step(t, "main", 0, 43)
	if h.call(t, 0, "turn", "main", "cat note").stdout != "prepared" {
		t.Fatal("trial files leaked into the adopted checkpoint")
	}

	c = startSession(t, h, "candidate", 30)
	c.exec(t, stepCommand(3), "46\n", 0)
	c.check(t, "trial", stepCommand(1), "47\n", 0)
	winner := h.step(t, "candidate", 2, 45)
	c.send(t, "commit")
	c.wait(t, 1)
	if !strings.Contains(c.stderr.String(), "branch changed") || h.call(t, 0, "head", "candidate").stdout != *winner.Receipt {
		t.Fatal("rewound session overwrote a concurrent writer")
	}
	h.waitSlots(t, 0)
}
func (c *sessionClient) wait(t *testing.T, want int) {
	t.Helper()
	err := c.cmd.Wait()
	c.stdin.Close()
	if c.cmd.ProcessState == nil || c.cmd.ProcessState.ExitCode() != want {
		t.Fatalf("session exit: %v, wanted %d: %s", err, want, c.stderr.String())
	}
}

func TestInteractiveSession(t *testing.T) {
	h := setupVM(t)
	h.call(t, 0, "fork", "main", "candidate")
	old := h.call(t, 0, "head", "candidate").stdout
	c := startSession(t, h, "candidate", 10)
	c.exec(t, stepCommand(1), "42\n", 0)
	if h.call(t, 0, "head", "candidate").stdout != old {
		t.Fatal("first result became durable")
	}
	h.call(t, 0, "fork", "candidate", "during")
	c.exec(t, "echo revised > note; printf '\\000\\377'", "\x00\xff", 0)
	c.send(t, "commit")
	r := c.reply(t)
	c.wait(t, 0)
	if r.Event != "committed" || r.Receipt == old || r.Receipt != h.call(t, 0, "head", "candidate").stdout {
		t.Fatal("missing durable receipt", r)
	}
	h.call(t, 0, "adopt", "main", "candidate", "--at", r.Receipt)
	h.step(t, "main", 0, 42)
	h.step(t, "during", 0, 41)
	if h.call(t, 0, "turn", "main", "cat note").stdout != "revised" {
		t.Fatal("missing published file")
	}

	old = h.call(t, 0, "head", "main").stdout
	for _, mode := range []string{"abort", "fail", "eof", "timeout", "invalid", "lost-race"} {
		seconds := 8
		if mode == "timeout" {
			seconds = 2
		}
		c := startSession(t, h, "main", seconds)
		c.exec(t, "echo temporary > note", "", 0)
		switch mode {
		case "abort":
			c.send(t, "abort")
			if c.reply(t).Event != "aborted" {
				t.Fatal("missing abort")
			}
			c.wait(t, 0)
		case "fail":
			c.exec(t, "echo failure; exit 7", "failure\n", 7)
			if c.reply(t).Event != "aborted" {
				t.Fatal("missing abort")
			}
			c.wait(t, 7)
		case "eof":
			c.stdin.Close()
			c.wait(t, 1)
		case "invalid":
			fmt.Fprintln(c.stdin, `{"op":"commmit"}`)
			c.wait(t, 1)
		case "timeout":
			c.wait(t, 1)
			if !strings.Contains(c.stderr.String(), "deadline") {
				t.Fatal(c.stderr.String())
			}
		case "lost-race":
			h.call(t, 0, "turn", "main", "echo winner > note")
			old = h.call(t, 0, "head", "main").stdout
			c.send(t, "commit")
			c.wait(t, 1)
			if !strings.Contains(c.stderr.String(), "branch changed") {
				t.Fatal(c.stderr.String())
			}
		}
		if old != h.call(t, 0, "head", "main").stdout {
			t.Fatalf("%s modified the head", mode)
		}
		h.waitSlots(t, 0)
	}
	if h.call(t, 0, "turn", "main", "cat note").stdout != "winner" {
		t.Fatal("concurrent checkpoint lost")
	}
}
func TestSessionLatency(t *testing.T) {
	countText := os.Getenv("BRANCHES_SAMPLES")
	if countText == "" {
		t.Skip("set BRANCHES_SAMPLES for paired trials")
	}
	n, err := strconv.Atoi(countText)
	if err != nil || n < 1 {
		t.Fatal("invalid sample count")
	}
	h := setupVM(t)
	var turns, sessions, first, warm, commit []float64
	for i := 0; i < n; i++ {
		h.call(t, 0, "fork", "main", "separate", "grouped")
		separate := func() {
			start := time.Now()
			for j := 1; j <= 4; j++ {
				h.step(t, "separate", 1, 41+j)
			}
			turns = append(turns, millis(start))
		}
		grouped := func() {
			start := time.Now()
			c := startSession(t, h, "grouped", 15)
			for j := 1; j <= 4; j++ {
				request := time.Now()
				c.exec(t, stepCommand(1), fmt.Sprintf("%d\n", 41+j), 0)
				if j == 1 {
					first = append(first, millis(start))
				} else {
					warm = append(warm, millis(request))
				}
			}
			at := time.Now()
			c.send(t, "commit")
			if c.reply(t).Receipt == "" {
				t.Fatal("missing receipt")
			}
			c.wait(t, 0)
			commit = append(commit, millis(at))
			sessions = append(sessions, millis(start))
		}
		if i%2 == 0 {
			separate()
			grouped()
		} else {
			grouped()
			separate()
		}
		h.step(t, "separate", 0, 45)
		h.step(t, "grouped", 0, 45)
		h.call(t, 0, "drop", "grouped", "separate")
		h.call(t, 0, "gc")
	}
	for _, s := range []struct {
		name string
		ms   []float64
	}{
		{"four durable turns", turns}, {"four calls and one commit", sessions}, {"first provisional result", first},
		{"subsequent provisional result", warm}, {"commit and exit", commit},
	} {
		p50, p95 := quantiles(s.ms)
		t.Logf("%s (%d): p50 %.2f ms, p95 %.2f ms", s.name, len(s.ms), p50, p95)
	}
}

// Each input is evaluated against the same live counter. Neither arm publishes.
func TestTrialLatency(t *testing.T) {
	pairs := os.Getenv("BRANCHES_TRIAL_PAIRS")
	if pairs == "" {
		t.Skip("set BRANCHES_TRIAL_PAIRS to compare fresh and rewound workers")
	}
	n, err := strconv.Atoi(pairs)
	if err != nil || n < 1 {
		t.Fatal("invalid trial pair count")
	}
	h := setupVM(t)
	original := h.call(t, 0, "head", "main").stdout
	images := h.images(t)
	var fresh, grouped, first, warm, exit []float64
	abort := func(c *sessionClient) {
		c.send(t, "abort")
		if c.reply(t).Event != "aborted" {
			t.Fatal("expected abort")
		}
		c.wait(t, 0)
	}
	for pair := 0; pair < n; pair++ {
		for arm := 0; arm < 2; arm++ {
			reuse := (pair+arm)%2 == 1
			start := time.Now()
			var worker *sessionClient
			if reuse {
				worker = startSession(t, h, "main", 60)
			}
			for delta := 1; delta <= 8; delta++ {
				at := time.Now()
				command := "test \"$(cat note)\" = base || exit 99; echo trial > note; " + stepCommand(delta)
				want := fmt.Sprintf("%d\n", 41+delta)
				if reuse {
					worker.check(t, "trial", command, want, 0)
					if delta == 1 {
						first = append(first, millis(start))
					} else {
						warm = append(warm, millis(at))
					}
				} else {
					single := startSession(t, h, "main", 60)
					single.exec(t, command, want, 0)
					abort(single)
				}
			}
			if reuse {
				at := time.Now()
				abort(worker)
				exit = append(exit, millis(at))
				grouped = append(grouped, millis(start))
			} else {
				fresh = append(fresh, millis(start))
			}
			if h.images(t) != images || h.call(t, 0, "head", "main").stdout != original {
				t.Fatal("benchmark published trial work")
			}
		}
	}
	h.step(t, "main", 0, 41)
	// A previously edited workspace needs one private save before its first
	// trial. Time that path separately from the entry-checkpoint batches.
	var afterEdit, repeat, commit []float64
	for range n {
		h.call(t, 0, "fork", "main", "prepared")
		c := startSession(t, h, "prepared", 60)
		c.exec(t, stepCommand(1), "42\n", 0)
		at := time.Now()
		c.check(t, "trial", stepCommand(8), "50\n", 0)
		afterEdit = append(afterEdit, millis(at))
		at = time.Now()
		c.check(t, "trial", stepCommand(8), "50\n", 0)
		repeat = append(repeat, millis(at))
		at = time.Now()
		c.send(t, "commit")
		receipt := c.reply(t).Receipt
		c.wait(t, 0)
		commit = append(commit, millis(at))
		if receipt != h.call(t, 0, "head", "prepared").stdout {
			t.Fatal("wrong prepared receipt")
		}
		h.step(t, "prepared", 0, 42)
		h.call(t, 0, "drop", "prepared")
		h.call(t, 0, "gc")
	}
	for _, phase := range []struct {
		name string
		ms   []float64
	}{{"fresh_batch", fresh}, {"trial_batch", grouped}, {"first_trial", first},
		{"subsequent_trial", warm}, {"abort_and_exit", exit}, {"first_after_edit", afterEdit},
		{"repeat_after_edit", repeat}, {"commit_after_trial", commit}} {
		p50, p95 := quantiles(phase.ms)
		t.Logf("trial phase=%s n=%d p50_ms=%.2f p95_ms=%.2f", phase.name, len(phase.ms), p50, p95)
	}
}

func TestSessionRequestGrammar(t *testing.T) {
	for _, line := range []string{
		`{}`, `[]`, `null`, `{"op":"abort","op":"commit"}`, `{"Op":"commit"}`,
		`{"op":"commit","command":null}`, `{"op":"commit","command":""}`,
		`{"op":"exec"}`, `{"op":"exec","command":"one","command":"two"}`,
		`{"op":"trial"}`, `{"op":"trial","command":null}`,
		`{"op":"commit"}{"op":"exec","command":"later"}`,
	} {
		if _, err := decodeRequest([]byte(line)); err == nil {
			t.Fatalf("accepted invalid request %s", line)
		}
	}
	if r, err := decodeRequest([]byte(`{"command":"echo \"ok\"","op":"exec"}`)); err != nil || *r.Command != `echo "ok"` {
		t.Fatalf("valid request: %+v %v", r, err)
	}
}
func TestSessionOutputDeadline(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := emitEvent(ctx, writer, "unread"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("write to unread pipe returned %v", err)
	}
}

func TestSessionAdmission(t *testing.T) {
	h := setupVM(t)
	h.call(t, 0, "fork", "main", "a", "b")
	a := startSession(t, h, "a", 12)
	b := startSession(t, h, "b", 12)
	h.waitSlots(t, 0)
	a.exec(t, "echo first", "first\n", 0)
	b.exec(t, "echo second", "second\n", 0)
	h.waitSlots(t, 2)
	h.call(t, 0, "fork", "main", "idle")
	if !strings.Contains(h.call(t, 1, "turn", "idle", "true").stderr, "slots are busy") {
		t.Fatal("waiting sessions bypassed admission")
	}
	a.send(t, "abort")
	if a.reply(t).Event != "aborted" {
		t.Fatal("missing abort")
	}
	a.wait(t, 0)
	h.call(t, 0, "turn", "idle", "true")
	if err := b.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	b.cmd.Wait()
	h.waitSlots(t, 0)
}
