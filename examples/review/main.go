// Command review tries candidate shell edits against a guest test and adopts the first passing state.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/bati668/branches/client"
)

func selectCandidate(ctx context.Context, c client.Client, parent, test, archive string, edits []string) error {
	prefix := "review-" + rand.Text()
	names := make([]string, len(edits))
	for i := range names {
		names[i] = fmt.Sprintf("%s-%d", prefix, i+1)
	}
	if err := c.Fork(ctx, parent, names...); err != nil {
		return err
	}
	for i, edit := range edits {
		review, err := c.Review(ctx, names[i], func(s *client.Session) error {
			if _, err := s.Exec(edit); err != nil {
				return err
			}
			output, err := s.Exec(test)
			if len(output) != 0 {
				os.Stderr.Write(output)
			}
			return err
		})
		var guest *client.CommandError
		if errors.As(err, &guest) {
			fmt.Fprintf(os.Stderr, "candidate %d rejected (guest status %d)\n", i+1, guest.Status)
			continue
		}
		if err == nil {
			var receipt string
			receipt, err = c.Adopt(ctx, parent, review)
			if err == nil {
				fmt.Printf("adopted candidate %d into %s at %s\n", i+1, parent, receipt)
				if archive != "" {
					if err := c.Export(ctx, review, archive); err != nil {
						return fmt.Errorf("export adopted candidate: %w (candidates retained: %s)", err, strings.Join(names, ", "))
					}
				}
				return c.Drop(ctx, names...)
			}
		}
		return fmt.Errorf("%w (candidates retained: %s)", err, strings.Join(names, ", "))
	}
	if err := c.Drop(ctx, names...); err != nil {
		return err
	}
	return errors.New("all candidates failed their guest command or test")
}

func main() {
	binary := flag.String("bin", "branches", "path to the branches CLI")
	store := flag.String("store", ".branches", "initialized store")
	parent := flag.String("parent", "main", "branch to update")
	test := flag.String("test", "", "guest shell command that must succeed")
	archive := flag.String("export", "", "write the successful candidate's /work to a new tar.gz file")
	flag.Parse()
	if *test == "" || flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: review -test GUEST_TEST [options] GUEST_EDIT [GUEST_EDIT ...]")
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	c := client.Client{Binary: *binary, Store: *store, Wait: 2 * time.Second}
	if err := selectCandidate(ctx, c, *parent, *test, *archive, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
