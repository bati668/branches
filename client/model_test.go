package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/bati668/branches/client"
)

// The peer records every commit request, even when a prior command failed.
// This lets the test observe the SDK's decision independently of the real CLI.
func TestMain(m *testing.M) {
	if os.Getenv("BRANCHES_TEST_REVIEW_PEER") == "1" {
		dir := os.Args[2] // --store DIR session ...
		dec, enc := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
		for {
			var req struct{ Op, Command string }
			if err := dec.Decode(&req); err != nil {
				os.Exit(0)
			}
			switch req.Op {
			case "exec", "trial":
				status := 0
				if req.Command == "fail" {
					status = 19
				}
				if err := enc.Encode(map[string]any{"event": "result", "status": status, "output_b64": "AP8="}); err != nil {
					os.Exit(1)
				}
			case "abort":
				enc.Encode(map[string]string{"event": "aborted"})
				os.Exit(0)
			case "commit":
				if err := os.WriteFile(filepath.Join(dir, "commit"), nil, 0600); err != nil {
					os.Exit(1)
				}
				if _, err := os.Stat(filepath.Join(dir, "lose-ack")); err == nil {
					os.Exit(1)
				}
				enc.Encode(map[string]string{"event": "committed", "receipt": "reviewed-generation"})
				os.Exit(0)
			default:
				os.Exit(2)
			}
		}
	}
	os.Exit(m.Run())
}

func TestEvaluateDoesNotRequestCommit(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRANCHES_TEST_REVIEW_PEER", "1")
	for _, edit := range []bool{false, true} {
		dir := t.TempDir()
		c := client.Client{Binary: bin, Store: dir}
		err := c.Evaluate(context.Background(), "base", func(s *client.Session) error {
			if edit {
				if _, err := s.Exec("ok"); err != nil {
					return err
				}
			}
			_, err := s.Trial("ok")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "commit")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected commit request, stat error: %v", err)
		}
	}
}

func TestReviewConformance(t *testing.T) {
	if os.Getenv("BRANCHES_LEAN") == "" {
		t.Skip("set BRANCHES_LEAN=1 with Lean on PATH")
	}
	raw, err := exec.Command("lean", "-DwarningAsError=true", "--run", "../formal/Review.lean").CombinedOutput()
	if err != nil {
		t.Fatalf("Lean: %v\n%s", err, raw)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRANCHES_TEST_REVIEW_PEER", "1")
	seen := map[string]bool{}
	for _, row := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Fields(row)
		if len(f) != 6 {
			t.Fatal(row)
		}
		n, en := strconv.Atoi(f[0])
		mask, em := strconv.Atoi(f[1])
		approve, ea := strconv.ParseBool(f[2])
		ack, er := strconv.ParseBool(f[3])
		wantCommit, ec := strconv.ParseBool(f[4])
		if en != nil || em != nil || ea != nil || er != nil || ec != nil || n < 0 || n > 3 || mask < 0 || mask >= 1<<n {
			t.Fatal(row)
		}
		key := strings.Join(f[:4], "/")
		if seen[key] {
			t.Fatalf("duplicate trace %s", key)
		}
		seen[key] = true
		dir := t.TempDir()
		if !ack {
			if err := os.WriteFile(filepath.Join(dir, "lose-ack"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		c := client.Client{Binary: bin, Store: dir}
		r, err := c.Review(context.Background(), "candidate", func(s *client.Session) error {
			out, err := s.Trial("fail")
			var guest *client.CommandError
			if !errors.As(err, &guest) || guest.Status != 19 || string(out) != "\x00\xff" {
				t.Fatalf("trial result: %x %v", out, err)
			}
			for i := 0; i < n; i++ {
				cmd := "fail"
				if mask&(1<<i) != 0 {
					cmd = "ok"
				}
				out, err := s.Exec(cmd)
				if err == nil && string(out) != "\x00\xff" {
					return fmt.Errorf("bad binary result %x", out)
				}
				// Intentionally ignore guest errors. A later success must not authorize commit.
			}
			if !approve {
				return errors.New("application veto")
			}
			return nil
		})
		_, statErr := os.Stat(filepath.Join(dir, "commit"))
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			t.Fatal(statErr)
		}
		if (statErr == nil) != wantCommit {
			t.Fatalf("incorrect commit decision for %s", row)
		}
		if f[5] == "-" {
			if err == nil || r != (client.Review{}) {
				t.Fatalf("unexpected receipt for %s: %+v %v", row, r, err)
			}
			if errors.Is(err, client.ErrCommitUnconfirmed) != wantCommit {
				t.Fatalf("incorrect uncertainty for %s: %v", row, err)
			}
		} else if err != nil || r.Receipt != f[5] || r.Branch != "candidate" {
			t.Fatalf("wrong receipt for %s: %+v %v", row, r, err)
		}
	}
	if len(seen) != 60 {
		t.Fatalf("got %d distinct traces", len(seen))
	}
	t.Log("60 public SDK traces matched the Lean commit decision and receipt")
}
