package cluster

import (
	"context"
	"errors"

	"github.com/hejw/basalt/internal/core/taskstate"
)

func sourceTask(t Task) Task {
	t.Tenant, t.Owner, t.Spec = poolTenant, "pool", neutralSpec(t.Spec)
	return t
}

// A cancelled bind can reach the node before or after the durable identity switch.
// Inspect both assignments and retire exactly the member reserved for this claim.
func discardBinding(ctx context.Context, t Task, inspect func(context.Context, Task) (string, error), apply func(context.Context, command) observation) observation {
	state, err := inspect(ctx, t)
	if err != nil {
		t = sourceTask(t)
		state, err = inspect(ctx, t)
	}
	if err != nil {
		return observation{Error: err.Error()}
	}
	if state == taskstate.Absent {
		return observation{State: state}
	}
	if state != taskstate.Stopped && state != taskstate.Created {
		out := apply(ctx, command{Task: t, Op: opStop})
		if out.Error != "" {
			return out
		}
	}
	return apply(ctx, command{Task: t, Op: opRemove})
}

func (w sessionWorker) bind(ctx context.Context, t Task) observation {
	if t.Deleting {
		state, err := w.inspect(ctx, t)
		if err == nil && state == "binding" {
			if err = w.b.Manager.StopForRemoval(ctx, t.ID); err != nil {
				return observation{Error: err.Error()}
			}
		}
		return discardBinding(ctx, t, w.inspect, w.apply)
	}
	err := w.b.BindWarm(ctx, t.workload())
	state, e := w.inspect(ctx, t)
	out := observation{State: state}
	if err = errors.Join(err, e); err != nil {
		out.Error = err.Error()
	}
	return out
}
