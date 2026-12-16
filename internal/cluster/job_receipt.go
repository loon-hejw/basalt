package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/rpc"
)

const opJob = "job-once"

type jobReceipt struct {
	Assignment string       `json:"assignment"`
	Completed  *observation `json:"completed,omitempty"`
}

// The worker owns command execution after accepting the dispatch. A replacement
// controller can reconnect and collect the same result without starting a job twice.
func runJobOnce(ctx context.Context, directory string, t Task, apply func(context.Context, command) observation) observation {
	failed := func(err error) observation { return observation{Error: err.Error()} }
	if t.Spec.Kind != "job" || t.State != "executing" {
		return failed(errors.New("invalid job assignment"))
	}
	raw, err := json.Marshal([]any{t.ID, t.Node, t.Tenant, t.Owner, t.Spec})
	if err != nil {
		return failed(err)
	}
	key := fmt.Sprintf("%x", sha256.Sum256(raw))
	dir := filepath.Join(directory, t.ID)
	lock, err := storage.Lock(filepath.Join(dir, "lock"), false, 0700)
	if err != nil {
		return failed(err)
	}
	defer lock.Close()
	path := filepath.Join(dir, "receipt.json")
	var receipt jobReceipt
	err = storage.ReadJSON(path, &receipt)
	switch {
	case err == nil:
		if receipt.Assignment != key {
			return failed(errors.New("job assignment changed"))
		}
		if receipt.Completed != nil {
			return *receipt.Completed
		}
		// Only a worker crash can leave this marker while the lock is free.
		return observation{Result: &rpc.Result{OutcomeUnknown: true, Error: "worker stopped before recording the command result"}}
	case !errors.Is(err, os.ErrNotExist):
		return failed(err)
	}
	receipt.Assignment = key
	if err := storage.WriteJSON(path, receipt, 0700, 0600); err != nil {
		return failed(err)
	}
	out := apply(ctx, command{Op: opCall, Task: t, Tool: rpc.Request{Op: rpc.OpExec, Args: t.Spec.Args, Timeout: t.Spec.Timeout}})
	if out.Result == nil {
		out.Result = &rpc.Result{OutcomeUnknown: true, Error: "worker could not verify the command result: " + out.Error}
	}
	receipt.Completed = &out
	if err := storage.WriteJSON(path, receipt, 0700, 0600); err != nil {
		return failed(err)
	}
	return out
}
