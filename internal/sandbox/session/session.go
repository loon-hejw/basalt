//go:build darwin || linux

package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/filetree"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/egress"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/snapshot"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

func (t Task) SecurityPolicy() *policy.Policy {
	if t.Workload == nil {
		return nil
	}
	return t.Workload.Spec.Policy
}

func (m *Manager) serveProxy(ctx context.Context, l net.Listener, t Task) (*egress.Server, []byte, error) {
	var protected []string
	for _, p := range m.profiles {
		if p.Endpoint != "" {
			u, _ := url.Parse(p.Endpoint)
			protected = append(protected, u.Hostname())
		}
	}
	p := &egress.Policy{Protected: protected}
	var tenant, owner string
	if t.Workload != nil {
		tenant, owner = t.Workload.Spec.Tenant, t.Workload.Spec.Owner
	}
	ca, err := p.Configure(t.SecurityPolicy(), tenant, owner)
	if err != nil {
		l.Close()
		return nil, nil, err
	}
	server := egress.NewServer(ctx, p)
	go server.Serve(l)
	return server, ca, nil
}

func (m *Manager) acquireCache(ctx context.Context, ws string, w *Workload) (*cachemount.Set, error) {
	return cachemount.AcquireMounted(ctx, filepath.Join(filepath.Dir(m.tasksDir), "dependency-caches"),
		w.Spec.CacheScope(m.version+"/"+filepath.Base(w.ImageRoot)), w.Spec.CacheMounts,
		cachemount.FileDigest(ctx, ws, w.Spec.Policy.PermitsRead))
}

func (m *Manager) run(ctx context.Context, dir string, t Task, opts execution, r rpc.Request) (result rpc.Result, err error) {
	if t.Workload == nil || len(t.Workload.Spec.CacheMounts) == 0 || r.Op != rpc.OpExec {
		return m.runCommand(ctx, dir, t, opts, r)
	}
	ws := opts.workspace
	if ws == "" {
		ws = filepath.Join(dir, "workspace")
	}
	cache, err := m.acquireCache(ctx, ws, t.Workload)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, cache.Close()) }()
	opts.caches = cache.Entries
	result, err = m.runCommand(ctx, dir, t, opts, r)
	if err == nil && result.ExitCode == 0 && !result.TimedOut {
		err = cache.Publish()
	}
	return result, err
}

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
func (m *Manager) CreateAssigned(ctx context.Context, id, storage, network string, ref *workspace.Ref, w *Workload) error {
	return m.initialize(ctx, id, storage, network, ref, false, w)
}
func (m *Manager) RestoreAssigned(ctx context.Context, id, storage, network string, ref *workspace.Ref, w *Workload) error {
	return m.initialize(ctx, id, storage, network, ref, true, w)
}
func (m *Manager) Lifecycle(ctx context.Context, op, id, storage string) error {
	return m.lifecycle(ctx, op, id, storage, nil)
}
func (m *Manager) StopForRemoval(ctx context.Context, id string) error {
	return m.lifecycle(ctx, "stop-for-removal", id, "", nil)
}
func (m *Manager) StartWorkspace(ctx context.Context, id, storage string, ref *workspace.Ref) error {
	return m.lifecycle(ctx, "start", id, storage, ref)
}
func (m *Manager) ServeStage(w http.ResponseWriter, r *http.Request, id string) {
	m.serveStage(w, r, id, "", 0)
}
func (m *Manager) ServeStageDelta(w http.ResponseWriter, r *http.Request, id string, store filetree.BlobStore, limit int64) {
	m.serveStage(w, r, id, store, limit)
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

func (m *Manager) adoptWorkspace(ctx context.Context, t Task, data string, syncNow bool) (snapshot.Backend, error) {
	shared, err := m.workspaceStorage(t)
	if err != nil {
		return nil, err
	}
	if err = shared.CheckConditions(ctx); err != nil {
		return nil, err
	}
	if err = m.slot(t.ID).Adopt(filepath.Join(data, "workspace")); err != nil {
		return nil, err
	}
	if syncNow {
		if _, err = rpc.UpdateWorkspace(ctx, shared, m.slot(t.ID), rpc.Request{Op: rpc.WorkspaceSync}); err != nil {
			return nil, err
		}
	}
	return shared, nil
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
		if err = prepareUpper(filepath.Join(data, "upper"), workload); err != nil {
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
		if shared, err = m.adoptWorkspace(ctx, t, data, false); err != nil {
			return err
		}
	}
	if restore {
		if err = m.pull(ctx, &t); err != nil {
			return err
		}
	} else {
		if workload == nil || workload.ImageRoot == "" && workload.Spec.Mode != "job" {
			args := []string{m.python(), "-I", "-m", "venv", "--copies", ".venv"}
			if workload != nil && workload.Isolation == "landlock" {
				args = append(args, "--without-pip")
			}
			if res, e := m.run(ctx, data, t, execution{workdir: rpc.Workspace, bootstrap: true}, rpc.Request{Args: args}); e != nil {
				return e
			} else if res.ExitCode != 0 {
				return fmt.Errorf("initialize task Python (exit %d): %s%s", res.ExitCode, res.Stdout, res.Stderr)
			}
		}
		if workload != nil && workload.Isolation == "landlock" && workload.Spec.Mode != driver.ModeJob {
			wheels := filepath.Join(m.runtimeDir, "rootfs/usr/share/python-wheels")
			script := "import glob, os, runpy, sys\nwheels=sorted(glob.glob(os.path.join(sys.argv[1], '*.whl')))\nsys.path[:0]=wheels\nsys.argv=['pip','--disable-pip-version-check','install','--no-index','--no-deps',*wheels]\nrunpy.run_module('pip',run_name='__main__')"
			if res, e := m.run(ctx, data, t, execution{workdir: rpc.Workspace}, rpc.Request{Args: []string{".venv/bin/python", "-I", "-c", script, wheels}}); e != nil {
				return e
			} else if res.ExitCode != 0 {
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

func (m *Manager) lifecycle(ctx context.Context, op, id, storage string, ref *workspace.Ref) error {
	if op == "stop" || op == "stop-for-removal" {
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
		switch t.State {
		case taskstate.Running:
			return nil
		case taskstate.Created:
			t.State = taskstate.Running
		case taskstate.Stopped:
			if err = m.pull(ctx, &t); err != nil {
				return err
			}
			t.State = taskstate.Running
		default:
			return errors.New("sync the pending workspace before starting")
		}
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
	switch r.Op {
	case rpc.OpTree:
		return rpc.DirectoryTree(root, r, t.SecurityPolicy().PermitsRead)
	case rpc.OpWrite:
		return rpc.Result{}, safefs.WriteFile(root, r.Path, r.Data)
	}
	var check func(string) bool
	if p := t.SecurityPolicy(); p != nil && len(p.DenyRead) > 0 {
		check = p.PermitsRead
	}
	data, err := safefs.ReadFileChecked(root, r.Path, check)
	return rpc.Result{Data: data}, err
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
		if t.Workload != nil && t.Workload.Spec.WritableRoot {
			overlay, err := m.lockFile(ctx, id, "overlay.lock", unix.LOCK_EX, os.O_CREATE|os.O_RDWR)
			if err != nil {
				return rpc.Result{}, err
			}
			defer overlay.Close()
		}
		opts.sharedLease = true
		execFn := func() (rpc.Result, error) {
			if opts.workspace == "" {
				if res, used, err := m.residentExec(ctx, t, req); used {
					return res, err
				}
			}
			return m.run(ctx, m.dataPath(id), t, opts, req)
		}
		if opts.record {
			return rpc.RecordExec(m.path(id), execFn)
		}
		return execFn()
	}
	res, err := run()
	if !errors.Is(err, errMissingQuota) {
		return res, err
	}
	if err := m.Lifecycle(ctx, "restore-quota", id, ""); err != nil {
		return rpc.Result{}, err
	}
	return run()
}

func (m *Manager) serveStage(w http.ResponseWriter, r *http.Request, id string, store filetree.BlobStore, limit int64) {
	lease, err := m.lock(r.Context(), id, unix.LOCK_EX)
	if err != nil {
		http.Error(w, "unknown stage", 404)
		return
	}
	defer lease.Close()
	t, err := m.Running(id)
	if err != nil || t.Workload == nil || t.Workload.Spec.Mode != driver.ModeJob || t.Workload.Spec.Tenant == "" || t.Workload.Spec.Workspace != nil {
		http.Error(w, "stage unavailable", 409)
		return
	}
	if err := safefs.WorkspaceTarget(t.Workload.Spec.WorkingDir); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	dir, maxBytes := m.dataPath(id), int64(t.Workload.Spec.DiskGiB)<<30
	ws := filepath.Join(dir, "workspace")
	if store != "" {
		rpc.ServeStageDelta(w, r, store, min(limit, maxBytes), ws, nil)
		return
	}
	(&rpc.StageHandler{
		MaxBytes: maxBytes,
		Import:   func(_ context.Context, rd io.Reader, lim int64) error { return rpc.ReplaceStageLimited(ws, rd, lim) },
		Export:   func(_ context.Context, out io.Writer) error { return filetree.PackLimited(out, ws, rpc.StageFormat, nil, maxBytes) },
		Run: func(ctx context.Context, c rpc.StageCommand, stdout, stderr io.Writer) (int, error) {
			opts := execution{workdir: c.WorkingDir, env: c.Env, stdin: c.Stdin, stdout: stdout, stderr: stderr}
			if c.WorkspaceAt != "" {
				opts.workspace = ws
			}
			res, e := m.run(ctx, dir, t, opts, rpc.Request{Op: rpc.OpExec, Args: c.Args, Timeout: c.Timeout})
			if e != nil {
				return -1, e
			}
			if res.TimedOut {
				return 124, nil
			}
			return res.ExitCode, nil
		},
	}).ServeHTTP(w, r)
}

func (m *Manager) backup(t Task) (snapshot.Backend, string, string, error) {
	p, err := m.profile(t.Storage)
	identity := t.ID + "/" + t.Runtime
	if pol := t.SecurityPolicy(); pol != nil {
		identity += "/" + pol.Digest()
	}
	dir := filepath.Join(m.dataPath(t.ID), "workspace")
	if err == nil && t.Workspace != nil {
		if p, err = snapshot.ForWorkspace(p, *t.Workspace); err == nil {
			p, err = p.Under("sessions")
		}
		dir, identity = string(m.slot(t.ID)), identity+"/"+t.Workspace.Key()
	}
	if t.Workload != nil {
		if t.Workload.Spec.WritableRoot {
			dir, identity = m.dataPath(t.ID), identity+"/private-oci-v1/"+filepath.Base(t.Workload.ImageRoot)
		}
		if t.Workload.Spec.RequiresDiskQuota() {
			identity += "/disk-" + strconv.Itoa(t.Workload.Spec.DiskGiB)
		}
	}
	return p, dir, identity, err
}

func (m *Manager) DiscardSnapshot(ctx context.Context, id, profile string, ref *workspace.Ref, fork bool) error {
	if profile == "local" {
		return nil
	}
	p, _, _, err := m.backup(Task{ID: id, Storage: profile, Workspace: ref})
	if err != nil {
		return err
	}
	if fork {
		bases, err := p.Under("fork-bases")
		if err != nil {
			return err
		}
		if err = bases.DiscardRevision(ctx, id); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err = p.DiscardRevision(ctx, id); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (m *Manager) push(ctx context.Context, t Task) error {
	if t.Storage == "local" {
		return nil
	}
	p, source, identity, err := m.backup(t)
	if err != nil {
		return err
	}
	dir, comment := m.path(t.ID), ""
	if t.ForkParent != "" {
		comment = "fork-parent=" + t.ForkParent
		bases, err := p.Under("fork-bases")
		if err != nil {
			return err
		}
		point, err := os.Open(filepath.Join(dir, "fork-base.tar.gz"))
		if err != nil {
			return err
		}
		if err = errors.Join(bases.Upload(ctx, t.ID, point), point.Close()); err != nil {
			return err
		}
	}
	f, err := os.CreateTemp(dir, ".upload-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	pack := filetree.PackWithComment
	if t.Workload != nil && t.Workload.Spec.WritableRoot {
		pack = filetree.PackPrivate
	}
	if err = pack(f, source, identity, comment); err != nil {
		return err
	}
	if _, err = f.Seek(0, 0); err != nil {
		return err
	}
	return p.Upload(ctx, t.ID, f)
}

func (m *Manager) pull(ctx context.Context, t *Task) error {
	if t.Storage == "local" {
		return nil
	}
	p, dest, identity, err := m.backup(*t)
	if err != nil {
		return err
	}
	r, err := p.Download(ctx, t.ID)
	if err != nil {
		return err
	}
	defer r.Close()
	dir, parentDir := m.path(t.ID), m.dataPath(t.ID)
	private := t.Workload != nil && t.Workload.Spec.WritableRoot
	if private {
		parentDir = filepath.Dir(parentDir)
	}
	pending, err := os.MkdirTemp(parentDir, ".restore-")
	if err != nil {
		return err
	}
	defer filetree.RemoveTree(pending)
	unpack := filetree.UnpackWithComment
	if private {
		unpack = filetree.UnpackPrivate
	}
	comment, err := unpack(r, pending, identity)
	if err != nil {
		return err
	}
	if t.Workspace != nil {
		slot := pending
		if private {
			slot = filepath.Join(pending, "view")
		}
		if _, err = workspace.Slot(slot).Base(); err != nil {
			return err
		}
	}
	parent := ""
	if comment != "" {
		var ok bool
		if parent, ok = strings.CutPrefix(comment, "fork-parent="); !ok || !taskid.Valid(parent) || parent == t.ID {
			return errors.New("invalid fork parent in snapshot")
		}
	}
	if t.ForkParent != "" && t.ForkParent != parent {
		return errors.New("snapshot fork parent differs from its assignment")
	}
	if parent != "" {
		bases, err := p.Under("fork-bases")
		if err != nil {
			return err
		}
		src, err := bases.Download(ctx, t.ID)
		if err != nil {
			return err
		}
		defer src.Close()
		point, err := os.CreateTemp(dir, ".restore-fork-")
		if err != nil {
			return err
		}
		defer os.Remove(point.Name())
		_, err = io.Copy(point, src)
		if err = errors.Join(err, point.Close()); err != nil {
			return err
		}
		if err = os.Rename(point.Name(), filepath.Join(dir, "fork-base.tar.gz")); err != nil {
			return err
		}
	}
	if err = filetree.ExchangeDirs(pending, dest); err != nil {
		return err
	}
	t.ForkParent = parent
	if t.Workload != nil {
		t.Workload.Spec.ForkParent = parent
	}
	return nil
}
