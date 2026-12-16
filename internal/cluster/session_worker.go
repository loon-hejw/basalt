package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/sandbox/session"
	"github.com/hejw/basalt/internal/workspace"
)

type sessionWorker struct{ b *session.Backend }

func (w sessionWorker) describe(r *Report) error {
	mode := w.b.IsolationMode()
	r.Backends[w.b.Name()] = Offer{DiskQuota: w.b.Name() == driver.Container && w.b.Manager.SupportsDiskQuota(), WritableRoot: w.b.Caps.SupportsOCIImages && mode != "landlock", Isolation: mode, Fork: true, CacheMounts: mode != "landlock" && cachemount.CheckScratch() == nil, WarmClaims: true, Policy: true, Arch: r.Arch, Profiles: w.b.Manager.Profiles(), Template: w.b.Manager.RuntimeVersion(), OCI: w.b.Caps.SupportsOCIImages, Offline: w.b.Manager.HasBundle(), Stages: true}
	offer := r.Backends[w.b.Name()]
	offer.Processes = w.b.Name() == driver.Container && mode == "userns"
	offer.Preview = offer.Processes
	r.Backends[w.b.Name()] = offer
	tasks, err := w.b.Manager.List()
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if t.Workload != nil && t.Workload.Spec.Tenant != "" && t.State == taskstate.Running {
			r.Live = append(r.Live, t.ID)
		}
	}
	return nil
}

func (w sessionWorker) inspect(ctx context.Context, t Task) (string, error) {
	inst, err := w.b.Inspect(ctx, t.ID)
	if errors.Is(err, os.ErrNotExist) {
		return taskstate.Absent, nil
	}
	if err != nil {
		return taskstate.Unknown, err
	}
	s := t.workload()
	if s.Network == "" {
		s.Network = driver.NetNone
	}
	if !reflect.DeepEqual(s, inst.Spec) {
		return taskstate.Unknown, errors.New("stored workload differs from assignment")
	}
	return inst.State, nil
}

func (w sessionWorker) apply(ctx context.Context, c command) observation {
	t := c.Task
	if c.Op == bindClaim {
		return w.bind(ctx, t)
	}
	state, err := w.inspect(ctx, t)
	out := observation{State: state}
	if err != nil {
		out.Error = err.Error()
		return out
	}
	switch c.Op {
	case "fork":
		err = w.b.Fork(ctx, t.ID, c.Children)
	case "merge":
		var merged *workspace.Report
		merged, err = w.b.Merge(ctx, t.ID)
		if err == nil {
			out.Result = &rpc.Result{Workspace: merged}
		}
	case opStatus:
		return out
	case opStart:
		if state == taskstate.Running {
			return out
		}
		if state == taskstate.Absent {
			begin := time.Now()
			if t.Provisioned {
				_, err = w.b.Restore(ctx, t.workload())
			} else {
				_, err = w.b.Create(ctx, t.workload())
			}
			out.DiskMS = time.Since(begin).Milliseconds()
		}
		if err == nil {
			begin := time.Now()
			err = w.b.Start(ctx, t.ID)
			out.BootMS = time.Since(begin).Milliseconds()
		}
	case opStop:
		if t.Deleting {
			err = w.b.Manager.StopForRemoval(ctx, t.ID)
		} else if state != taskstate.Stopped {
			err = w.b.Stop(ctx, t.ID)
		}
	case opDiscard:
		err = w.b.Manager.DiscardSnapshot(ctx, t.ID, t.Spec.Storage, t.workload().Workspace, t.ForkParent != "")
	case opRemove:
		if state == taskstate.Absent {
			return out
		}
		if t.Deleting && state == taskstate.SyncPending {
			err = w.b.Manager.StopForRemoval(ctx, t.ID)
		}
		if err == nil {
			err = w.b.Remove(ctx, t.ID, false)
		}
	case opCall:
		if state != taskstate.Running {
			err = fmt.Errorf("sandbox is %s", state)
			break
		}
		res, e := w.b.Call(ctx, t.ID, c.Tool)
		err = e
		if err == nil {
			out.Result = &res
		}
	default:
		err = errors.New("unknown worker operation")
	}
	var inspectErr error
	out.State, inspectErr = w.inspect(ctx, t)
	if err = errors.Join(err, inspectErr); err != nil {
		out.Error = err.Error()
	}
	return out
}

func (w sessionWorker) stage(rw http.ResponseWriter, r *http.Request, id string, store filetree.BlobStore, limit int64) {
	if store != "" {
		w.b.Manager.ServeStageDelta(rw, r, id, store, limit)
		return
	}
	w.b.Manager.ServeStage(rw, r, id)
}
