package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/driver"
)

func sandboxBranch(ctx context.Context, b driver.Backend, op string, args []string, streams driver.JobIO) error {
	branch, ok := b.(driver.Brancher)
	if !ok {
		return fmt.Errorf("%s does not support fork", b.Name())
	}
	if op == "merge" {
		if len(args) != 1 || !id.Valid(args[0]) {
			return errors.New("merge requires one child sandbox ID")
		}
		r, err := branch.Merge(ctx, args[0])
		if err != nil {
			return err
		}
		if err = json.NewEncoder(streams.Stdout).Encode(r); err != nil {
			return err
		}
		if r.Rejected() {
			return exitStatus(2)
		}
		return nil
	}
	fs := flag.NewFlagSet("fork", flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	n := fs.Int("count", 1, "number of independent children from this checkpoint (1..32)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || !id.Valid(fs.Arg(0)) || *n < 1 || *n > 32 {
		return errors.New("usage: sandbox fork [--count 1..32] PARENT_ID")
	}
	children := make([]string, *n)
	for i := range children {
		var err error
		children[i], err = id.New()
		if err != nil {
			return err
		}
	}
	if err := branch.Fork(ctx, fs.Arg(0), children); err != nil {
		return fmt.Errorf("fork with child IDs %s: %w", strings.Join(children, ", "), err)
	}
	for _, child := range children {
		if _, err := fmt.Fprintln(streams.Stdout, child); err != nil {
			return err
		}
	}
	return nil
}
