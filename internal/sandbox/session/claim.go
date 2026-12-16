package session

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/egress"
	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/sys/unix"
)

func (b *Backend) BindWarm(ctx context.Context, s driver.Spec) (err error) {
	if s.Driver == "" {
		s.Driver = b.Kind
	}
	if err := driver.ApplyPolicy(&s); err != nil {
		return err
	}
	if err := driver.Validate(b.Kind, b.Caps, s); err != nil {
		return err
	}
	if err := egress.CheckCredentials(s.Policy, s.Tenant, s.Owner); err != nil {
		return err
	}
	m := b.Manager
	lock, err := m.lock(ctx, s.ID, unix.LOCK_EX)
	if err != nil {
		return err
	}
	defer lock.Close()
	t, err := m.Running(s.ID)
	if err != nil {
		return err
	}
	if t.Workload == nil {
		return errors.New("warm sandbox has no assignment")
	}
	if reflect.DeepEqual(t.Workload.Spec, s) {
		return nil
	}
	if !reflect.DeepEqual(t.Workload.Spec, s.WarmSource()) {
		return errors.New("sandbox is not a matching unclaimed pool member")
	}
	if err = m.stopProcesses(ctx, s.ID); err != nil {
		return err
	}
	t.Workload.Spec = s
	t.Workspace = s.Workspace
	t.State = "binding"
	if err = save(m.path(s.ID), t); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if clean := removeQuota(s.ID, t.Workload); clean != nil {
				err = errors.Join(err, clean)
				return
			}
			err = errors.Join(err, removeTaskDirectory(m.path(s.ID)))
		}
	}()
	if s.Workspace != nil {
		revisions, err := m.workspaceStorage(t)
		if err != nil {
			return err
		}
		if err = revisions.CheckConditions(ctx); err != nil {
			return err
		}
		if err = m.slot(s.ID).Adopt(filepath.Join(m.dataPath(s.ID), "workspace")); err != nil {
			return err
		}
		if _, err = rpc.UpdateWorkspace(ctx, revisions, m.slot(s.ID), rpc.Request{Op: rpc.WorkspaceSync}); err != nil {
			return err
		}
	}
	t.State = "running"
	return save(m.path(s.ID), t)
}
