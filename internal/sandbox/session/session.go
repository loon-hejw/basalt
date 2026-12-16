//go:build darwin || linux

package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/snapshot"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

func (m *Manager) Create(ctx context.Context, storage, network string) (string, error) {
	return m.CreateWorkspace(ctx, storage, network, nil)
}

func (m *Manager) CreateWorkspace(ctx context.Context, storage, network string, ref *workspace.Ref) (string, error) {
	id, err := taskid.New()
	if err != nil {
		return "", err
	}
	return id, m.initialize(ctx, id, storage, network, ref, false, nil)
}

func (m *Manager) slot(id string) workspace.Slot {
	return workspace.Slot(filepath.Join(m.dataPath(id), "view"))
}

func (m *Manager) workspaceStorage(t Task) (snapshot.Backend, error) {
	if t.Workspace == nil {
		return nil, errors.New("create this session with --workspace to share project files")
	}
	p, err := m.profile(t.Storage)
	if err != nil {
		return nil, err
	}
	return snapshot.ForWorkspace(p, *t.Workspace)
}

func (m *Manager) initialize(ctx context.Context, id, storage, network string, ref *workspace.Ref, restore bool, workload *Workload) (err error) {
	if !taskid.Valid(id) {
		return errors.New("invalid task ID")
	}
	if network != "none" && network != "public" {
		return errors.New("network must be none or public")
	}
	if storage != "local" {
		if _, err = m.profile(storage); err != nil {
			return err
		}
	}
	dir := m.path(id)
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, removeTaskDirectory(dir), removeQuota(id, workload))
		}
	}()
	data, err := createData(dir, workload)
	if err != nil {
		return err
	}
	dirs := []string{"workspace", "home", "tmp"}
	if workload != nil && workload.Spec.WritableRoot {
		dirs = append(dirs, "upper", "work")
	}
	for _, name := range dirs {
		if err = os.Mkdir(filepath.Join(data, name), 0700); err != nil {
			return err
		}
	}
	if workload != nil && workload.Spec.WritableRoot {
		if err := prepareUpper(filepath.Join(data, "upper"), workload); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	if err = prepareQuota(id, workload); err != nil {
		return err
	}
	t := Task{Workload: workload, ID: id, Storage: storage, Network: network, State: taskstate.Running, Runtime: m.version, Workspace: ref}
	if workload != nil {
		t.ForkParent = workload.Spec.ForkParent
	}
	var shared snapshot.Backend
	if ref != nil {
		shared, err = m.workspaceStorage(t)
		if err != nil {
			return err
		}
		if err = shared.CheckConditions(ctx); err != nil {
			return err
		}
		if err = m.slot(id).Adopt(filepath.Join(data, "workspace")); err != nil {
			return err
		}
	}
	if restore {
		if err = m.pull(ctx, &t); err != nil {
			return err
		}
	} else {
		if workload == nil || workload.ImageRoot == "" && workload.Spec.Mode != "job" {
			// The base interpreter must come from the release, including ensurepip's offline wheel.
			args := []string{m.python(), "-I", "-m", "venv", "--copies", ".venv"}
			if workload != nil && workload.Isolation == "landlock" {
				args = append(args, "--without-pip")
			}
			res, err := m.run(ctx, data, t, execution{workdir: rpc.Workspace, bootstrap: true}, rpc.Request{Args: args})
			if err != nil {
				return err
			}
			if res.ExitCode != 0 {
				return fmt.Errorf("initialize task Python (exit %d): %s%s", res.ExitCode, res.Stdout, res.Stderr)
			}
		}
		if workload != nil && workload.Isolation == "landlock" && workload.Spec.Mode != driver.ModeJob {
			wheels := filepath.Join(m.runtimeDir, "rootfs/usr/share/python-wheels")
			script := "import glob, os, runpy, sys\nwheels=sorted(glob.glob(os.path.join(sys.argv[1], '*.whl')))\nsys.path[:0]=wheels\nsys.argv=['pip','--disable-pip-version-check','install','--no-index','--no-deps',*wheels]\nrunpy.run_module('pip',run_name='__main__')"
			res, err := m.run(ctx, data, t, execution{workdir: rpc.Workspace}, rpc.Request{Args: []string{".venv/bin/python", "-I", "-c", script, wheels}})
			if err != nil {
				return err
			}
			if res.ExitCode != 0 {
				return fmt.Errorf("seed offline Python (exit %d): %s%s", res.ExitCode, res.Stdout, res.Stderr)
			}
		}
		if ref != nil {
			if _, err = rpc.UpdateWorkspace(ctx, shared, m.slot(id), rpc.Request{Op: rpc.WorkspaceSync}); err != nil {
				return err
			}
		}
	}
	if workload != nil && !restore {
		t.State = taskstate.Created
	}
	return save(dir, t)
}

func (m *Manager) Call(ctx context.Context, id string, r rpc.Request) (rpc.Result, error) {
	if err := r.ValidateTool(); err != nil {
		return rpc.Result{}, err
	}
	if r.Op == rpc.OpExec {
		return m.runJob(ctx, id, execution{record: true, workdir: r.WorkingDir, env: r.Env, stdout: r.Stdout, stderr: r.Stderr}, r)
	}
	lockMode := unix.LOCK_SH
	if r.IsWorkspace() {
		lockMode = unix.LOCK_EX
	}
	lease, err := m.lock(ctx, id, lockMode)
	if err != nil {
		return rpc.Result{}, err
	}
	defer lease.Close()
	t, err := m.Running(id)
	if err != nil {
		return rpc.Result{}, err
	}
	if rpc.IsProcessOp(r.Op) {
		return m.processes(ctx, t, r)
	}
	if r.IsWorkspace() {
		if err := m.checkIdleProcesses(ctx, t); err != nil {
			return rpc.Result{}, err
		}
		p, err := m.workspaceStorage(t)
		if err != nil {
			return rpc.Result{}, err
		}
		return rpc.UpdateWorkspace(ctx, p, m.slot(id), r)
	}
	if r.Op == rpc.OpLog || r.Op == rpc.OpLogs {
		return rpc.ExecutionLogs(m.path(id), r)
	}
	root, err := os.OpenRoot(filepath.Join(m.dataPath(id), "workspace"))
	if err != nil {
		return rpc.Result{}, err
	}
	defer root.Close()
	if r.Op == rpc.OpTree {
		var p *policy.Policy
		if t.Workload != nil {
			p = t.Workload.Spec.Policy
		}
		return rpc.DirectoryTree(root, r, p.PermitsRead)
	}
	if r.Op == rpc.OpWrite {
		return rpc.Result{}, safefs.WriteFile(root, r.Path, r.Data)
	}
	var check func(string) bool
	if p := t.SecurityPolicy(); p != nil && len(p.DenyRead) > 0 {
		check = p.PermitsRead
	}
	data, err := safefs.ReadFileChecked(root, r.Path, check)
	return rpc.Result{Data: data}, err
}

// A project task backup includes the matching base and the complete private
// environment. Its scope and archive identity must match on cold restore.

func (m *Manager) CreateAssigned(ctx context.Context, id, storage, network string, ref *workspace.Ref, w *Workload) error {
	return m.initialize(ctx, id, storage, network, ref, false, w)
}

func (m *Manager) RestoreAssigned(ctx context.Context, id, storage, network string, ref *workspace.Ref, w *Workload) error {
	return m.initialize(ctx, id, storage, network, ref, true, w)
}

func (m *Manager) runJob(ctx context.Context, id string, opts execution, req rpc.Request) (rpc.Result, error) {
	run := func() (rpc.Result, error) {
		lease, err := m.lock(ctx, id, unix.LOCK_SH)
		if err != nil {
			return rpc.Result{}, err
		}
		defer lease.Close()
		t, err := m.Running(id)
		if err != nil {
			return rpc.Result{}, err
		}
		// Only writable execs share the overlay upper/work pair. Resource reads
		// need the lifecycle lease, but never mount that overlay.
		if t.Workload != nil && t.Workload.Spec.WritableRoot {
			overlay, err := m.lockFile(ctx, id, "overlay.lock", unix.LOCK_EX, os.O_CREATE|os.O_RDWR)
			if err != nil {
				return rpc.Result{}, err
			}
			defer overlay.Close()
		}
		opts.sharedLease = true
		exec := func() (rpc.Result, error) {
			if opts.workspace == "" {
				if res, used, err := m.residentExec(ctx, t, req); used {
					return res, err
				}
			}
			return m.run(ctx, m.dataPath(id), t, opts, req)
		}
		if opts.record {
			return rpc.RecordExec(m.path(id), exec)
		}
		return exec()
	}
	res, err := run()
	if !errors.Is(err, errMissingQuota) {
		return res, err
	}
	// No process has started. Serialize only the repair, then reopen the
	// shared lease and check the task's state before launching the command.
	if err := m.Lifecycle(ctx, "restore-quota", id, ""); err != nil {
		return rpc.Result{}, err
	}
	return run()
}
