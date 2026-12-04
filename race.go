package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bati668/branches/client"
)

// Zero leaves selection open. A positive candidate number reserves publication.
// A negative decision stops the batch on an infrastructure error.
type raceGate struct{ decision atomic.Int64 }

func (g *raceGate) reserve(event int64) bool {
	return event != 0 && g.decision.CompareAndSwap(0, event)
}

func raceWorkspace(ctx context.Context, dir string, db *sql.DB, name, at, check string, edits []string, parallel int, wait time.Duration) (client.RaceResult, error) {
	var result client.RaceResult
	base, err := lookup(db, name)
	if err != nil {
		return result, err
	}
	if at != "" && base.receipt() != at {
		return result, errHeadMoved
	}
	slots, err := filepath.Glob(filepath.Join(dir, "locks", "slot-*"))
	if err != nil {
		return result, err
	}
	workers := min(len(edits), parallel, len(slots))
	if workers < 1 {
		return result, errors.New("race requires a candidate and an available worker configuration")
	}

	// Cancellation targets individual workers so the winner can finish its
	// checkpoint while losing guest commands and admissions are interrupted.
	contexts := make([]context.Context, workers)
	cancel := make([]context.CancelFunc, workers)
	for i := range contexts {
		contexts[i], cancel[i] = context.WithCancel(ctx)
		defer cancel[i]()
	}
	cancelPeers := func(owner int) {
		for i, stop := range cancel {
			if i != owner {
				stop()
			}
		}
	}
	var gate raceGate
	var next atomic.Int64
	var group sync.WaitGroup
	var terminalErr error   // Written only by the goroutine that reserves the gate.
	var lastRejection error // Written only by the final candidate in input order.
	for worker, workerCtx := range contexts {
		group.Add(1)
		go func() {
			defer group.Done()
			for workerCtx.Err() == nil && gate.decision.Load() == 0 {
				number := next.Add(1)
				if number > int64(len(edits)) {
					return
				}
				receipt, err := editWorkspace(workerCtx, dir, db, name, base.receipt(), wait, nil, func(v *vm) (bool, error) {
					for step, command := range []string{edits[number-1], check} {
						status, output, err := v.execute(command)
						if err != nil {
							return false, err
						}
						if status != 0 {
							if number == int64(len(edits)) {
								stage := []string{"edit", "test"}[step]
								lastRejection = fmt.Errorf("candidate %d %s exited %d: %s", number, stage, status, strings.TrimSpace(string(output)))
							}
							return false, nil
						}
					}
					if workerCtx.Err() != nil || !gate.reserve(number) {
						return false, workerCtx.Err()
					}
					cancelPeers(worker)
					return true, nil
				})
				if gate.decision.Load() == number {
					terminalErr = err
					if receipt != nil {
						result = client.RaceResult{Candidate: int(number), Review: client.Review{Branch: name, Receipt: *receipt}}
					}
					return
				}
				if err != nil && gate.reserve(-1) {
					terminalErr = err
					cancelPeers(worker)
					return
				}
			}
		}()
	}
	group.Wait()
	if result.Receipt != "" {
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if terminalErr != nil {
		return result, terminalErr
	}
	return result, fmt.Errorf("no candidate passed: %w", lastRejection)
}
