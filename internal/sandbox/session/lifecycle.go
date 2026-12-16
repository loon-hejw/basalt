//go:build darwin || linux

package session

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

func (m *Manager) Lifecycle(ctx context.Context, op, id, storage string) error {
	return m.lifecycle(ctx, op, id, storage, nil)
}

// StopForRemoval drains in-flight calls before the controller retires the private snapshot.
func (m *Manager) StopForRemoval(ctx context.Context, id string) error {
	return m.lifecycle(ctx, "stop-for-removal", id, "", nil)
}

func (m *Manager) StartWorkspace(ctx context.Context, id, storage string, ref *workspace.Ref) error {
	return m.lifecycle(ctx, "start", id, storage, ref)
}

func (m *Manager) lifecycle(ctx context.Context, op, id, storage string, ref *workspace.Ref) error {
	if op == "stop" || op == "stop-for-removal" {
		// A pending start may be waiting on another session's dependency cache.
		// Cancel it before waiting for the exclusive lifecycle lock.
		read, err := m.lock(ctx, id, unix.LOCK_SH)
		if err != nil {
			return err
		}
		task, err := m.load(id)
		if err == nil && (storage == "" || storage == task.Storage) {
			err = m.quiesceProcesses(ctx, id)
		}
		read.Close()
		if err != nil {
			return err
		}
	}
	lease, err := m.lock(ctx, id, unix.LOCK_EX)
	if errors.Is(err, os.ErrNotExist) && op == "start" && storage != "" && storage != "local" {
		return m.initialize(ctx, id, storage, "none", ref, true, nil)
	}
	if err != nil {
		return err
	}
	defer lease.Close()
	t, err := m.load(id)
	if err != nil {
		return err
	}
	if storage != "" && storage != t.Storage {
		return errors.New("storage differs from the existing task")
	}
	if ref != nil && (t.Workspace == nil || *ref != *t.Workspace) {
		return errors.New("workspace differs from existing task")
	}
	if op == "stop" || op == "stop-for-removal" || op == "rm" {
		if err := m.stopProcesses(ctx, id); err != nil {
			return err
		}
	}
	switch op {
	case "start":
		if t.Workload != nil {
			if err = t.Workload.Spec.CheckPolicy(); err != nil {
				return err
			}
		}
		if t.State == taskstate.Running {
			return nil
		}
		if t.State == taskstate.Created {
			t.State = taskstate.Running
			break
		}
		if t.State != taskstate.Stopped {
			return errors.New("sync the pending workspace before starting")
		}
		if err = m.pull(ctx, &t); err != nil {
			return err
		}
		t.State = taskstate.Running
	case "restore-quota":
		if t.State != taskstate.Running {
			return fmt.Errorf("task %s is %s", id, t.State)
		}
		return prepareQuota(id, t.Workload)
	case "stop-for-removal":
		t.State = taskstate.Stopped
	case "stop", "sync":
		if t.State == taskstate.Stopped || t.State == taskstate.Created {
			return nil
		}
		if t.Workload != nil && t.Workload.Spec.Mode == driver.ModeJob && op == "stop" {
			t.State = taskstate.Stopped
			break
		}
		if op == "stop" {
			t.State = taskstate.SyncPending
			if err = save(m.path(id), t); err != nil {
				return err
			}
		}
		if err = m.push(ctx, t); err != nil {
			return err
		}
		if t.State == taskstate.SyncPending {
			t.State = taskstate.Stopped
		}
	case "rm":
		if t.State != taskstate.Stopped && t.State != taskstate.Created {
			return errors.New("stop and sync the task before removing it")
		}
		if err := removeQuota(id, t.Workload); err != nil {
			return err
		}
		return removeTaskDirectory(m.path(id))
	default:
		return fmt.Errorf("unknown task operation %s", op)
	}
	return save(m.path(id), t)
}
