package cluster

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/preview"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/sandbox/session"
	"github.com/hejw/basalt/internal/tracecontext"
)

type sessionWorker struct{ b *session.Backend }

func (w sessionWorker) describe(r *Report) error {
	mode := w.b.IsolationMode()
	procs := w.b.Name() == driver.Container && mode == "userns"
	r.Backends[w.b.Name()] = Offer{
		DiskQuota: w.b.Name() == driver.Container && w.b.Manager.SupportsDiskQuota(),
		WritableRoot: w.b.Caps.SupportsOCIImages && mode != "landlock",
		Isolation: mode, Fork: true, CacheMounts: mode != "landlock" && cachemount.CheckScratch() == nil,
		WarmClaims: true, Policy: true, Processes: procs, Preview: procs,
		Arch: r.Arch, Profiles: w.b.Manager.Profiles(), Template: w.b.Manager.RuntimeVersion(),
		OCI: w.b.Caps.SupportsOCIImages, Offline: w.b.Manager.HasBundle(), Stages: true,
	}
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
	s.Network = cmp.Or(s.Network, driver.NetNone)
	if !reflect.DeepEqual(s, inst.Spec) {
		return taskstate.Unknown, errors.New("stored workload differs from assignment")
	}
	return inst.State, nil
}

func (w sessionWorker) bind(ctx context.Context, t Task) observation {
	if t.Deleting {
		if state, err := w.inspect(ctx, t); err == nil && state == "binding" {
			if err = w.b.Manager.StopForRemoval(ctx, t.ID); err != nil {
				return observation{Error: err.Error()}
			}
		}
		return discardBinding(ctx, t, w.inspect, w.apply)
	}
	return finalizeObservation(observation{}, func() (string, error) { return w.inspect(ctx, t) }, w.b.BindWarm(ctx, t.workload()))
}

func (w sessionWorker) apply(ctx context.Context, c command) observation {
	t := c.Task
	if c.Op == bindClaim {
		return w.bind(ctx, t)
	}
	return applyOps(ctx, c, w.inspect, func(state string, out *observation) (bool, error) {
		var err error
		switch c.Op {
		case "fork":
			err = w.b.Fork(ctx, t.ID, c.Children)
		case "merge":
			if merged, e := w.b.Merge(ctx, t.ID); e != nil {
				err = e
			} else {
				out.Result = &rpc.Result{Workspace: merged}
			}
		case opStart:
			if state == taskstate.Running {
				return true, nil
			}
			if state == taskstate.Absent {
				out.DiskMS, err = measureMS(func() error {
					if t.Provisioned {
						_, e := w.b.Restore(ctx, t.workload())
						return e
					}
					_, e := w.b.Create(ctx, t.workload())
					return e
				})
			}
			if err == nil {
				out.BootMS, err = measureMS(func() error { return w.b.Start(ctx, t.ID) })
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
				return true, nil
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
			} else if res, e := w.b.Call(ctx, t.ID, c.Tool); e != nil {
				err = e
			} else {
				out.Result = &res
			}
		default:
			err = errors.New("unknown worker operation")
		}
		return false, err
	})
}

func (w sessionWorker) stage(rw http.ResponseWriter, r *http.Request, id string, store filetree.BlobStore, limit int64) {
	if store != "" {
		w.b.Manager.ServeStageDelta(rw, r, id, store, limit)
		return
	}
	w.b.Manager.ServeStage(rw, r, id)
}

func (w sessionWorker) servePreview(out http.ResponseWriter, r *http.Request, key string, port int) {
	t, err := w.b.Manager.Running(key)
	if err != nil || t.State != taskstate.Running || t.Workload == nil || !allowsLocalPreview(&t.Workload.Spec, r, port) {
		http.Error(out, "preview target denied", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodHead && r.Header.Get(preview.ProbeHeader) == "1" {
		capability, err := w.b.Call(r.Context(), key, rpc.Request{Op: rpc.OpProcessCapabilities})
		if err != nil || capability.Stdout != rpc.ProcessCapability {
			http.Error(out, "this container session does not support preview", http.StatusConflict)
			return
		}
		out.Header().Set(preview.ProbeHeader, "1")
		out.WriteHeader(http.StatusNoContent)
		return
	}
	transport := tracecontext.Transport{
		Base: preview.Transport(func(ctx context.Context) (net.Conn, error) { return w.b.Manager.DialProcessPort(ctx, key, port) }),
		Name: "basalt.preview.container",
	}
	preview.Forward(out, r, transport, url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}, r.Header.Get(preview.PathHeader), "", "", true)
}
