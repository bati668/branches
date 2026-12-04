package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	if len(seen) != 16 {
		t.Fatal("missing model transitions")
	}
	t.Log("16 session transitions agreed")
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
	c.send(t, "exec", command)
	r := c.reply(t)
	data, err := base64.StdEncoding.DecodeString(r.Output)
	if err != nil || r.Event != "result" || r.Receipt != "" || r.Status != status || string(data) != want {
		t.Fatalf("unexpected result: %+v (%q)", r, data)
	}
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

func TestSessionRequestGrammar(t *testing.T) {
	for _, line := range []string{
		`{}`, `[]`, `null`, `{"op":"abort","op":"commit"}`, `{"Op":"commit"}`,
		`{"op":"commit","command":null}`, `{"op":"commit","command":""}`,
		`{"op":"exec"}`, `{"op":"exec","command":"one","command":"two"}`,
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
