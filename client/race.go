package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
)

// RaceResult identifies the winning edit (starting at 1) and its committed checkpoint.
type RaceResult struct {
	Candidate int `json:"candidate"`
	Review
}

// Race applies edits in separate copies of the same checkpoint. The first edit
// whose command and acceptance test both exit zero reserves the commit. Supply
// at to pin the starting receipt, or leave it empty to use the entry head.
func (c Client) Race(ctx context.Context, branch, at, check string, parallel int, edits ...string) (RaceResult, error) {
	var result RaceResult
	if parallel < 1 || len(edits) == 0 || check == "" || c.Wait < 0 {
		return result, errors.New("race requires edits, a test, positive parallelism and nonnegative wait")
	}
	args := []string{"race", "--parallel", strconv.Itoa(parallel), "--test", check, "--wait", c.Wait.String()}
	if at != "" {
		args = append(args, "--at", at)
	}
	args = append(args, "--", branch)
	cmd := c.command(ctx, append(args, edits...)...)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	var output, diagnostic bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &diagnostic
	if err := cmd.Start(); err != nil {
		return result, err
	}
	if err := cmd.Wait(); err != nil {
		var exit *exec.ExitError
		if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() < 0 {
			err = errors.Join(ErrCommitUnconfirmed, err)
		}
		return result, commandError(ctx, err, diagnostic.String())
	}
	if err := json.Unmarshal(output.Bytes(), &result); err != nil || result.Candidate < 1 || result.Candidate > len(edits) || result.Branch != branch || !validReceipt(result.Receipt) {
		return RaceResult{}, fmt.Errorf("%w: invalid race receipt", ErrCommitUnconfirmed)
	}
	return result, nil
}
