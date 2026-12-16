package driver

import (
	"context"
	"errors"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/workspace"
)

// Brancher accepts preassigned IDs so a controller can reserve quota and
// retry provisioning the same children after a lost worker response.
type Brancher interface {
	Fork(context.Context, string, []string) error
	Merge(context.Context, string) (*workspace.Report, error)
}

func ValidateFork(parent string, children []string) error {
	if !id.Valid(parent) || len(children) < 1 || len(children) > 32 {
		return errors.New("fork requires a valid parent and 1..32 children")
	}
	seen := map[string]bool{parent: true}
	for _, child := range children {
		if !id.Valid(child) || seen[child] {
			return errors.New("fork requires distinct sandbox IDs")
		}
		seen[child] = true
	}
	return nil
}
