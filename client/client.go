// Package client runs reviewed Linux workspace changes through the local branches CLI.
package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Client uses an initialized store. The zero value uses branches on PATH and
// .branches in the working directory. A configured Client can be shared by callers.
type Client struct {
	Binary string
	Store  string
	// Wait bounds contention for an execution slot. Zero requests immediate admission.
	Wait time.Duration
}

// Review identifies the exact generation returned by a committed review.
// Keep this value until adoption. A later head lookup could select different work.
type Review struct {
	Branch  string `json:"branch"`
	Receipt string `json:"receipt"`
}

func (c Client) command(ctx context.Context, args ...string) *exec.Cmd {
	binary := c.Binary
	if binary == "" {
		binary = "branches"
	}
	var global []string
	if c.Store != "" {
		global = append(global, "--store", c.Store)
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		seconds := remaining / time.Second
		if remaining%time.Second > 0 {
			seconds++
		}
		global = append(global, "--timeout", strconv.FormatInt(max(1, int64(seconds)), 10))
	}
	cmd := exec.CommandContext(ctx, binary, append(global, args...)...)
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

func (c Client) run(ctx context.Context, args ...string) (string, error) {
	cmd := c.command(ctx, args...)
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	out, err := cmd.Output()
	if err != nil {
		return "", commandError(ctx, err, diagnostic.String())
	}
	return strings.TrimSpace(string(out)), nil
}

func commandError(ctx context.Context, err error, diagnostic string) error {
	if ctx.Err() != nil {
		err = errors.Join(err, ctx.Err())
	}
	if message := strings.TrimSpace(diagnostic); message != "" {
		return fmt.Errorf("%w: %s", err, message)
	}
	return err
}

// Fork creates all candidate names from the parent's current checkpoint atomically.
func (c Client) Fork(ctx context.Context, parent string, names ...string) error {
	_, err := c.run(ctx, append([]string{"fork", parent}, names...)...)
	return err
}

// Receipts are opaque tokens. Newlines or whitespace indicate an incomplete
// or malformed protocol response rather than a usable generation.
func validReceipt(value string) bool {
	return value != "" && !strings.ContainsAny(value, " \t\r\n")
}

// Adopt advances parent to the candidate generation returned by Review.
// It fails if the reviewed candidate or its parent has since advanced.
func (c Client) Adopt(ctx context.Context, parent string, reviewed Review) (string, error) {
	if reviewed.Branch == "" || !validReceipt(reviewed.Receipt) {
		return "", errors.New("adoption requires a committed review")
	}
	next, err := c.run(ctx, "adopt", "--at", reviewed.Receipt, "--", parent, reviewed.Branch)
	if err != nil {
		return "", err
	}
	if !validReceipt(next) {
		return "", fmt.Errorf("%w: missing adopted parent generation", ErrCommitUnconfirmed)
	}
	return next, nil
}

// Export writes the reviewed workspace as a gzip-compressed tar at destination.
// The CLI pins the receipt when it selects its private worker and verifies the
// transfer before creating destination. Existing files are preserved.
func (c Client) Export(ctx context.Context, reviewed Review, destination string) error {
	if reviewed.Branch == "" || !validReceipt(reviewed.Receipt) || destination == "" {
		return errors.New("export requires a branch, generation receipt and output path")
	}
	if c.Wait < 0 {
		return errors.New("worker wait must be nonnegative")
	}
	args := []string{"export", "--at", reviewed.Receipt}
	if c.Wait > 0 {
		args = append(args, "--wait", c.Wait.String())
	}
	_, err := c.run(ctx, append(args, "--", reviewed.Branch, destination)...)
	return err
}

// Drop removes the named branches in one transaction. The CLI's gc command
// reclaims checkpoint images once they have no references.
func (c Client) Drop(ctx context.Context, names ...string) error {
	_, err := c.run(ctx, append([]string{"drop"}, names...)...)
	return err
}
