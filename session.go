package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// States and events are also evaluated in formal/Session.lean.
type sessionState string

const (
	emptySession   sessionState = "empty"
	activeSession  sessionState = "active"
	publishSession sessionState = "publish"
	discardSession sessionState = "discard"
)

func sessionStep(s sessionState, event string) sessionState {
	if s == publishSession || s == discardSession {
		return s
	}
	switch event {
	case "trial":
		return s
	case "ok":
		return activeSession
	case "commit":
		if s == activeSession {
			return publishSession
		}
	}
	return discardSession
}

type sessionRequest struct {
	Op      string  `json:"op"`
	Command *string `json:"command"`
}

func decodeRequest(line []byte) (sessionRequest, error) {
	var r sessionRequest
	dec := json.NewDecoder(bytes.NewReader(line))
	token, err := dec.Token()
	if err != nil {
		return r, err
	}
	if token != json.Delim('{') {
		return r, errors.New("expected a request object")
	}
	seen := map[string]bool{}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return r, err
		}
		key, ok := token.(string)
		if !ok || (key != "op" && key != "command") || seen[key] {
			return r, fmt.Errorf("unknown or duplicate session field %q", key)
		}
		seen[key] = true
		value, err := dec.Token()
		if err != nil {
			return r, err
		}
		text, ok := value.(string)
		if !ok {
			return r, fmt.Errorf("%s must be a string", key)
		}
		if key == "op" {
			r.Op = text
		} else {
			r.Command = &text
		}
	}
	if _, err = dec.Token(); err != nil {
		return r, err
	}
	if _, err = dec.Token(); err != io.EOF {
		return r, errors.New("expected one request per line")
	}

	switch r.Op {
	case "exec", "trial":
		if r.Command == nil {
			return r, fmt.Errorf("%s requires command", r.Op)
		}
	case "commit", "abort":
		if r.Command != nil {
			return r, fmt.Errorf("%s takes no command", r.Op)
		}
	default:
		return r, fmt.Errorf("unknown session operation %q", r.Op)
	}
	return r, nil
}

type incoming struct {
	request sessionRequest
	err     error
}

// Bound request size and decouple a stalled caller from the lifetime of its VM.
func readSession(ctx context.Context, input io.Reader) <-chan incoming {
	requests := make(chan incoming)
	go func() {
		defer close(requests)
		scan := bufio.NewScanner(input)
		scan.Buffer(make([]byte, 4096), 512<<10)
		for scan.Scan() {
			r, err := decodeRequest(scan.Bytes())
			select {
			case requests <- incoming{r, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
		if err := scan.Err(); err != nil {
			select {
			case requests <- incoming{err: err}:
			case <-ctx.Done():
			}
		}
	}()
	return requests
}
func nextSessionRequest(ctx context.Context, requests <-chan incoming) (sessionRequest, error) {
	if err := ctx.Err(); err != nil {
		return sessionRequest{}, err
	}
	select {
	case next, ok := <-requests:
		if !ok {
			return sessionRequest{}, errors.New("session input closed before commit or abort")
		}
		return next.request, next.err
	case <-ctx.Done():
		return sessionRequest{}, ctx.Err()
	}
}

// A slow stdout consumer can fill a pipe. Do not let it pin an execution slot.
// The CLI exits after this operation, closing any remaining pipe descriptors.
func emitEvent(ctx context.Context, out io.Writer, event any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- json.NewEncoder(out).Encode(event) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func session(dir string, db *sql.DB, name string, timeout, wait time.Duration, input io.Reader, out io.Writer) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	requests := readSession(ctx, input)
	req, err := nextSessionRequest(ctx, requests)
	if err != nil {
		return 1, err
	}
	if req.Op == "abort" {
		return 0, emitEvent(ctx, out, map[string]string{"event": "aborted"})
	}
	if req.Op == "commit" {
		return 1, errors.New("cannot commit an empty session")
	}
	// Hold a worker only after the first command request.
	deadline, _ := ctx.Deadline()
	status := 0
	receipt, err := editWorkspace(dir, db, name, "", deadline, wait, nil, func(v *vm) (bool, error) {
		state := emptySession
		// A restored worker starts with the branch tag at its entry checkpoint.
		// An exec establishes a new baseline for the next group of trials.
		refresh := false
		for {
			event := req.Op
			if req.Op == "commit" && state == emptySession {
				return false, errors.New("cannot commit an empty session")
			}
			if req.Op == "exec" || req.Op == "trial" {
				var data []byte
				var err error
				var code int
				if req.Op == "trial" {
					code, data, err = v.trial(*req.Command, refresh)
					refresh = false
				} else {
					code, data, err = v.execute(*req.Command)
					refresh = true
					status = code
					event = "ok"
					if code != 0 {
						event = "fail"
					}
				}
				if err != nil {
					return false, err
				}
				// Output is provisional until the committed event with its receipt.
				if err := emitEvent(ctx, out, struct {
					Event  string `json:"event"`
					Status int    `json:"status"`
					Output string `json:"output_b64"`
				}{"result", code, base64.StdEncoding.EncodeToString(data)}); err != nil {
					return false, err
				}
			}
			state = sessionStep(state, event)
			switch state {
			case publishSession:
				return true, nil
			case discardSession:
				return false, nil
			}
			req, err = nextSessionRequest(ctx, requests)
			if err != nil {
				return false, err
			}
		}
	})
	if err != nil {
		return 1, err
	}
	if receipt == nil {
		return status, emitEvent(ctx, out, map[string]string{"event": "aborted"})
	}
	// The head is durable before acknowledging the commit. A disconnect here
	// can lose the acknowledgement; callers can inspect the head to reconcile.
	return 0, emitEvent(ctx, out, map[string]string{"event": "committed", "receipt": *receipt})
}
