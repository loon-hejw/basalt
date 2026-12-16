package microvm

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"

	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/egress"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/snapshot"
)

const opBindWarm = "bind-warm-member"

type bindingRequest struct {
	ctx   context.Context
	spec  driver.Spec
	reply chan error
}

func (b *Backend) BindWarm(ctx context.Context, s driver.Spec) error {
	if s.Driver == "" {
		s.Driver = b.Name()
	}
	if err := driver.ApplyPolicy(&s); err != nil {
		return err
	}
	if err := driver.Validate(driver.MicroVM, b.Capabilities(), s); err != nil {
		return err
	}
	if err := egress.CheckCredentials(s.Policy, s.Tenant, s.Owner); err != nil {
		return err
	}
	store, t, err := b.Config.Find(s.ID)
	if err != nil {
		return err
	}
	defer store.Close()
	if !t.ClusterManaged || t.Spec == nil {
		return errors.New("warm disk is not cluster managed")
	}
	if t.Binding {
		return errors.New("warm member is being consumed")
	}
	bound := reflect.DeepEqual(*t.Spec, s)
	if !bound && !reflect.DeepEqual(*t.Spec, s.WarmSource()) {
		return errors.New("warm disk assignment mismatch")
	}
	// A new TLS trust bundle is installed during VM preparation. Bind the disk
	// under its writer lease and restart only for claims requiring new credentials.
	if t.State == taskstate.Running {
		if bound {
			return nil
		}
		if s.Policy == nil || len(s.Policy.Secrets) == 0 {
			raw, err := json.Marshal(s)
			if err != nil {
				return err
			}
			_, err = rpc.Local(filepath.Join(netutil.RunDir, s.ID, "control.sock")).Call(ctx, rpc.Request{Op: opBindWarm, Data: raw})
			return err
		}
		if err = StopContext(ctx, s.ID); err != nil {
			return err
		}
	}
	disk, lease, err := store.claim(s.ID)
	if err != nil {
		return err
	}
	if disk.Spec == nil || (!reflect.DeepEqual(*disk.Spec, s) && !reflect.DeepEqual(*disk.Spec, s.WarmSource())) {
		lease.Close()
		return errors.New("warm disk assignment changed")
	}
	disk.Binding = true
	disk.Spec, disk.Workspace = &s, s.Workspace
	err = save(store.task(s.ID), disk)
	err = errors.Join(err, lease.Close())
	if err != nil {
		return err
	}
	if b.Config.launch == nil {
		return errors.New("supervisor launcher is required")
	}
	return b.Config.launch(disk.Storage, s.ID, 0)
}

// Reserve the writer's manifest before importing any tenant data. A failed bind
// is retired with its disk, including if the original HTTP caller has gone away.
func (s *supervisor) bindTools(req bindingRequest, old *toolServer, stops <-chan chan error) (*toolServer, error) {
	ctx, cancel := context.WithTimeout(req.ctx, toolDrainTimeout)
	defer cancel()
	old.stopAccepting()
	s.task.Spec, s.task.Workspace, s.task.Binding = &req.spec, req.spec.Workspace, true
	if err := save(s.store.task(s.task.ID), s.task); err != nil {
		return nil, err
	}
	target := *s
	type imported struct {
		revisions snapshot.Backend
		err       error
	}
	ready := make(chan imported, 1)
	finished := make(chan struct{})
	defer func() { cancel(); <-finished }()
	go func() {
		defer close(finished)
		if err := old.drainContext(ctx); err != nil {
			ready <- imported{err: err}
			return
		}
		old.close()
		if err := old.retireProcesses(ctx, s.machine.guest); err != nil {
			ready <- imported{err: err}
			return
		}
		revisions, err := target.prepareWorkspace(ctx)
		ready <- imported{revisions, err}
	}()
	// Only this goroutine can publish a new socket or clear the consumed marker.
	// A stalled import cannot delay Stop or publish after its caller disconnects.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case s.reply = <-stops:
		return nil, errors.New("VM stopping")
	case <-s.machine.done:
		return nil, errors.New("VM exited during binding")
	case result := <-ready:
		if err := errors.Join(result.err, ctx.Err()); err != nil {
			return nil, err
		}
		fresh, err := target.listenTools(result.revisions)
		if err != nil {
			return nil, err
		}
		s.task.Binding = false
		if err := save(s.store.task(s.task.ID), s.task); err != nil {
			s.task.Binding = true
			fresh.close()
			return nil, err
		}
		return fresh, nil
	}
}

func claimAdmin(stop rpc.Handler, bind chan<- bindingRequest, closing <-chan struct{}) rpc.Handler {
	return func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
		if r.Op != opBindWarm {
			return stop(ctx, r)
		}
		var spec driver.Spec
		if err := json.Unmarshal(r.Data, &spec); err != nil {
			return rpc.Result{}, err
		}
		req := bindingRequest{ctx: ctx, spec: spec, reply: make(chan error, 1)}
		select {
		case bind <- req:
		case <-ctx.Done():
			return rpc.Result{}, ctx.Err()
		case <-closing:
			return rpc.Result{}, errors.New("VM stopping")
		}
		select {
		case err := <-req.reply:
			return rpc.Result{}, err
		case <-ctx.Done():
			return rpc.Result{}, ctx.Err()
		case <-closing:
			return rpc.Result{}, errors.New("VM stopping")
		}
	}
}
