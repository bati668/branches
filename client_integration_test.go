package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bati668/branches/client"
)

// Compile the runnable consumer as a different module, with an empty dependency
// graph beyond the public client. Only the external CLI uses CGO and QEMU.
func buildReviewConsumer(t *testing.T) string {
	t.Helper()
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	main, err := os.ReadFile(filepath.Join(root, "examples/review/main.go"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), main, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off", "GOPROXY=off", "GOSUMDB=off",
			"GOTOOLCHAIN=local", "GOMODCACHE="+filepath.Join(dir, "modcache"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("external build: %v\n%s", err, out)
		}
	}
	run("mod", "init", "example.org/repair-runner")
	run("mod", "edit", "-require=github.com/bati668/branches@v0.0.0", "-replace=github.com/bati668/branches="+root)
	run("build", "-mod=mod", "-o", "review", ".")
	return filepath.Join(dir, "review")
}

func TestGoClientReview(t *testing.T) {
	h := setupVM(t)
	c := client.Client{Binary: h.bin, Store: h.dir, Wait: time.Second}
	ctx := context.Background()
	if err := c.Fork(ctx, "main", "candidate", "rival"); err != nil {
		t.Fatal(err)
	}
	old := h.call(t, 0, "head", "candidate").stdout
	images := h.images(t)
	if err := c.Evaluate(ctx, "candidate", func(s *client.Session) error {
		if _, err := s.Exec(stepCommand(2)); err != nil {
			return err
		}
		for range 3 {
			out, err := s.Trial(stepCommand(5))
			if err != nil || string(out) != "48\n" {
				t.Fatalf("disposable trial: %q %v", out, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if h.call(t, 0, "head", "candidate").stdout != old || h.images(t) != images {
		t.Fatal("successful evaluation published a checkpoint")
	}
	veto := errors.New("unexpected test output")
	var saved *client.Session
	r, err := c.Review(ctx, "candidate", func(s *client.Session) error {
		saved = s
		if out, err := s.Exec(stepCommand(9)); err != nil || string(out) != "50\n" {
			t.Fatalf("first command: %q %v", out, err)
		}
		return veto
	})
	if !errors.Is(err, veto) || r.Receipt != "" {
		t.Fatalf("veto: %+v %v", r, err)
	}
	if _, err := saved.Exec("true"); err == nil {
		t.Fatal("session survived its callback")
	}
	func() {
		defer func() {
			if recover() != veto {
				t.Fatal("callback panic not propagated")
			}
		}()
		_, _ = c.Review(ctx, "candidate", func(s *client.Session) error {
			if _, err := s.Exec("echo tentative > note"); err != nil {
				t.Fatal(err)
			}
			panic(veto)
		})
	}()
	r, err = c.Review(ctx, "candidate", func(s *client.Session) error {
		out, guestErr := s.Exec("printf '\\000\\377'; exit 17")
		var guest *client.CommandError
		if !errors.As(guestErr, &guest) || guest.Status != 17 || string(out) != "\x00\xff" {
			t.Fatalf("lost guest diagnostics: %q %v", out, guestErr)
		}
		return nil
	})
	var guest *client.CommandError
	if !errors.As(err, &guest) || r.Receipt != "" {
		t.Fatalf("ignored error committed: %+v %v", r, err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		_, err := c.Review(cancelCtx, "candidate", func(s *client.Session) error {
			if _, err := s.Exec(stepCommand(1)); err != nil {
				return err
			}
			close(started)
			_, err := s.Exec("sleep 20")
			return err
		})
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("cancel setup: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("session did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("lost cancellation: %v", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("cancellation did not reap CLI")
	}
	h.waitSlots(t, 0)
	if h.call(t, 0, "head", "candidate").stdout != old {
		t.Fatal("uncommitted SDK review changed head")
	}

	review := func(name string, delta int) client.Review {
		r, err := c.Review(ctx, name, func(s *client.Session) error {
			out, err := s.Exec(stepCommand(delta))
			if err != nil {
				return err
			}
			value := strings.TrimSpace(string(out))
			if _, err := s.Exec("printf %s " + value + " > reviewed-counter"); err != nil {
				return err
			}
			if _, err := s.Trial("rm reviewed-counter; exit 3"); !errors.As(err, &guest) || guest.Status != 3 {
				t.Fatalf("unexpected trial result: %v", err)
			}
			_, err = s.Trial("test \"$(cat reviewed-counter)\" = " + value)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := review("candidate", 1)
	rival := review("rival", 9)
	latest := review("candidate", 1)
	if _, err := c.Adopt(ctx, "main", first); err == nil {
		t.Fatal("accepted stale candidate")
	}
	blob, err := json.Marshal(latest)
	if err != nil {
		t.Fatal(err)
	}
	var restored client.Review
	if err := json.Unmarshal(blob, &restored); err != nil {
		t.Fatal(err)
	}
	parent, err := c.Adopt(ctx, "main", restored)
	if err != nil || parent != h.call(t, 0, "head", "main").stdout {
		t.Fatalf("adopt: %q %v", parent, err)
	}
	if _, err := c.Adopt(ctx, "main", rival); err == nil {
		t.Fatal("accepted stale parent")
	}
	if err := c.Drop(ctx, "candidate", "rival"); err != nil {
		t.Fatal(err)
	}
	h.call(t, 0, "gc")
	h.step(t, "main", 0, 43)
	if got := h.call(t, 0, "turn", "main", "cat reviewed-counter").stdout; got != "43" {
		t.Fatal(got)
	}
}

func TestExternalGoConsumer(t *testing.T) {
	h := setupVM(t)
	bin := buildReviewConsumer(t)
	cmd := exec.Command(bin, "-bin", h.bin, "-store", h.dir, "-test", "test \"$(cat answer)\" = 42",
		"echo 41 > answer; "+stepCommand(9), "echo 42 > answer; "+stepCommand(1))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "candidate 1 rejected") || !strings.Contains(string(out), "adopted candidate 2") {
		t.Fatalf("consumer: %v\n%s", err, out)
	}
	if strings.Contains(h.call(t, 0, "list").stdout, "review-") {
		t.Fatal("candidate cleanup incomplete")
	}
	h.call(t, 0, "gc")
	h.step(t, "main", 0, 42)
	if h.call(t, 0, "turn", "main", "cat answer").stdout != "42" {
		t.Fatal("adopted wrong file")
	}
}
