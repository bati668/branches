package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// CommandError is a failed guest command. Exec and Trial also return its output.
type CommandError struct{ Status int }

func (e *CommandError) Error() string {
	return fmt.Sprintf("guest command exited with status %d", e.Status)
}

// ErrCommitUnconfirmed means a commit was attempted but a valid receipt did not
// arrive. Re-executing the command may apply it twice.
var ErrCommitUnconfirmed = errors.New("commit outcome unconfirmed")

// Session is valid inside a Review or Evaluate callback. Exec and Trial run serially.
type Session struct {
	mu          sync.Mutex
	ctx         context.Context
	enc         *json.Encoder
	dec         *json.Decoder
	ran, closed bool
	failure     error
}

type event struct {
	Event   string  `json:"event"`
	Status  *int    `json:"status"`
	Output  *[]byte `json:"output_b64"`
	Receipt string  `json:"receipt"`
}

// Exec runs a shell command and returns its combined stdout and stderr. Every
// Exec must succeed for the session to commit, even if its error is ignored.
func (s *Session) Exec(command string) ([]byte, error) {
	return s.run("exec", command)
}

// Trial runs a command and restores the group's baseline before returning its
// output. Trials before any Exec use the entry checkpoint. The first Trial
// after a successful Exec captures the current working state as a new baseline.
// A guest CommandError is a trial result and leaves the review usable. Errors
// in execution or restoration prevent commit. A review needs at least one Exec.
func (s *Session) Trial(command string) ([]byte, error) {
	return s.run("trial", command)
}

func (s *Session) run(op, command string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("session is closed")
	}
	if s.failure != nil {
		return nil, s.failure
	}
	if err := s.ctx.Err(); err != nil {
		s.failure = err
		return nil, err
	}
	err := s.enc.Encode(struct {
		Op      string `json:"op"`
		Command string `json:"command"`
	}{op, command})
	var reply event
	if err == nil {
		err = s.dec.Decode(&reply)
	}
	if err == nil && (reply.Event != "result" || reply.Status == nil || *reply.Status < 0 || *reply.Status > 255 || reply.Output == nil || reply.Receipt != "") {
		err = errors.New("invalid guest result from branches CLI")
	}
	if err != nil {
		s.failure = err
		return nil, err
	}
	if op == "exec" {
		s.ran = true
	}
	if *reply.Status != 0 {
		guestErr := &CommandError{Status: *reply.Status}
		if op == "exec" {
			s.failure = guestErr
		}
		return *reply.Output, guestErr
	}
	return *reply.Output, nil
}

func (s *Session) finish(callbackErr error, publish bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if callbackErr != nil || s.failure != nil {
		if callbackErr == nil {
			return "", s.failure
		}
		if s.failure == nil || errors.Is(callbackErr, s.failure) {
			return "", callbackErr
		}
		return "", errors.Join(callbackErr, s.failure)
	}
	if err := s.ctx.Err(); err != nil {
		return "", err
	}
	if publish && !s.ran {
		return "", errors.New("cannot commit an empty review")
	}
	op := "abort"
	if publish {
		op = "commit"
	}
	err := s.enc.Encode(map[string]string{"op": op})
	var ack event
	if err == nil {
		err = s.dec.Decode(&ack)
	}
	if !publish {
		if err == nil && (ack.Event != "aborted" || ack.Receipt != "" || ack.Output != nil || ack.Status != nil) {
			err = errors.New("expected an aborted session")
		}
		return "", err
	}
	if err == nil && (ack.Event != "committed" || !validReceipt(ack.Receipt) || ack.Output != nil || ack.Status != nil) {
		err = errors.New("expected a committed generation receipt")
	}
	if err != nil {
		return "", errors.Join(ErrCommitUnconfirmed, err)
	}
	return ack.Receipt, nil
}

// Review executes work against one private VM. A nil callback result commits
// its successful commands and returns their generation. A callback error or
// panic before commit discards provisional work. The context bounds the CLI;
// callback code doing other work must observe ctx itself.
func (c Client) Review(ctx context.Context, name string, work func(*Session) error) (Review, error) {
	receipt, err := c.session(ctx, name, work, true)
	if err != nil {
		return Review{}, err
	}
	return Review{Branch: name, Receipt: receipt}, nil
}

// Evaluate runs a callback in a disposable workspace. Exec can prepare a
// fixture and Trial can evaluate many inputs. Even successful preparation is
// discarded when the callback finishes. Evaluate returns after the CLI exits.
func (c Client) Evaluate(ctx context.Context, name string, work func(*Session) error) error {
	_, err := c.session(ctx, name, work, false)
	return err
}

func (c Client) session(ctx context.Context, name string, work func(*Session) error, publish bool) (receipt string, err error) {
	if work == nil {
		return "", errors.New("session requires a callback")
	}
	if c.Wait < 0 {
		return "", errors.New("worker wait must be nonnegative")
	}
	args := []string{"session"}
	if c.Wait > 0 {
		args = append(args, "--wait", c.Wait.String())
	}
	cmd := c.command(ctx, append(args, "--", name)...)
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return "", commandError(ctx, err, "")
	}
	s := &Session{ctx: ctx, enc: json.NewEncoder(in), dec: json.NewDecoder(out)}
	defer func() {
		// EOF rolls back the CLI session when work returned an error or panicked.
		// Close both ends before reaping so a failed client cannot block its worker.
		in.Close()
		out.Close()
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		waitErr := cmd.Wait()
		if err != nil && waitErr != nil {
			// Guest failures already carry a status, and an application veto closes
			// stdin deliberately. Preserve those errors without adding an EOF diagnostic.
			if s.failure != nil || errors.Is(err, ErrCommitUnconfirmed) || ctx.Err() != nil {
				err = commandError(ctx, err, diagnostic.String())
			}
		}
		// A received committed receipt is authoritative even if the CLI is
		// interrupted after sending it.
	}()
	return s.finish(work(s), publish)
}
