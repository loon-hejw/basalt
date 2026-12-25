package session

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/cgroups"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container/isolation"
	"github.com/hejw/basalt/internal/egress"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

type Backend struct {
	Manager *Manager
	Kind    string
	Caps    driver.Capabilities
	PinFork func([]string) (io.Closer, error)
	Prepare func(context.Context, driver.Spec) (*Workload, error)
}

func (b *Backend) Name() string                      { return b.Kind }
func (b *Backend) Capabilities() driver.Capabilities { return b.Caps }
func (b *Backend) IsolationMode() string             { return b.Manager.isolation }
func (b *Backend) Doctor(ctx context.Context) error  { return b.Manager.Doctor(ctx) }
func (b *Backend) Start(ctx context.Context, id string) error {
	return b.Manager.Lifecycle(ctx, "start", id, "")
}
func (b *Backend) Sync(ctx context.Context, id string) error {
	return b.Manager.Lifecycle(ctx, "sync", id, "")
}
func (b *Backend) Resume(ctx context.Context, id, storage string, ref *workspace.Ref) error {
	return b.Manager.StartWorkspace(ctx, id, storage, ref)
}
func (b *Backend) Stop(ctx context.Context, id string) error {
	return b.Manager.Lifecycle(ctx, "stop", id, "")
}
func (b *Backend) Call(ctx context.Context, id string, r rpc.Request) (rpc.Result, error) {
	return b.Manager.Call(ctx, id, r)
}
func (b *Backend) Create(ctx context.Context, s driver.Spec) (driver.Instance, error) {
	return b.createOrRestore(ctx, s, false)
}
func (b *Backend) Restore(ctx context.Context, s driver.Spec) (driver.Instance, error) {
	return b.createOrRestore(ctx, s, true)
}

func (b *Backend) instance(t Task) driver.Instance {
	s := driver.Spec{Driver: b.Kind, Mode: driver.ModeSession, Storage: t.Storage, Workspace: t.Workspace, Network: driver.NetNone}
	if t.Network == "public" {
		s.Network = driver.NetEgress
	}
	mode := b.Manager.isolation
	if t.Workload != nil {
		s, mode = t.Workload.Spec, cmp.Or(t.Workload.Isolation, mode)
	}
	return driver.Instance{IsolationMode: mode, ID: t.ID, ParentID: t.ForkParent, Spec: s, Driver: b.Kind, State: t.State}
}

func (b *Backend) validateSpec(s *driver.Spec) error {
	s.Driver = cmp.Or(s.Driver, b.Kind)
	if err := driver.ApplyPolicy(s); err != nil {
		return err
	}
	if err := egress.CheckCredentials(s.Policy, s.Tenant, s.Owner); err != nil {
		return err
	}
	return driver.Validate(b.Kind, b.Caps, *s)
}

func (b *Backend) prepare(ctx context.Context, s driver.Spec) (*Workload, error) {
	if err := b.validateSpec(&s); err != nil {
		return nil, err
	}
	if s.Mode == driver.ModeService {
		return nil, errors.New("workspace sessions cannot host a service")
	}
	if s.Network == driver.NetBridge || len(s.Ports) > 0 || s.Privileged || len(s.Mounts) > 0 {
		return nil, errors.New("sandbox sessions require none or egress networking and a private workspace")
	}
	if len(s.CacheMounts) > 0 {
		if err := cachemount.CheckScratch(); err != nil {
			return nil, err
		}
	}
	if s.Template != "" && s.Template != "bundle" {
		return nil, fmt.Errorf("unknown offline bundle %q", s.Template)
	}
	if b.Kind == driver.Container && s.RequiresDiskQuota() {
		if !b.Manager.SupportsDiskQuota() {
			return nil, errors.New("hard disk_gib requires a Linux worker with an XFS data directory mounted with prjquota and quota administration privileges")
		}
		for _, mt := range s.CacheMounts {
			if mt.Mode != "readonly" {
				return nil, errors.New("hard disk_gib requires read-only external cache mounts")
			}
		}
	}
	if s.Image == "" && b.Manager.runtimeDir == "" {
		return nil, errors.New("specify an OCI image or install the offline runtime alongside basalt")
	}
	s.Storage, s.Network = cmp.Or(s.Storage, "local"), cmp.Or(s.Network, driver.NetNone)
	w := &Workload{Spec: s}
	if b.Prepare != nil {
		var err error
		if w, err = b.Prepare(ctx, s); err != nil {
			return nil, err
		}
	}
	if err := b.Manager.chooseIsolation(ctx, w); err != nil {
		if w.ImageLease != nil {
			w.ImageLease.Close()
		}
		return nil, err
	}
	explicitQuota := s.CPUs > 0 || s.MemoryMiB > 0 || s.Policy != nil && s.Policy.PidsMax > 0
	if b.Kind == driver.Container && (w.Isolation != "landlock" || explicitQuota || os.Getenv("BASALT_CGROUP_ROOT") != "") {
		w.PidsMax = cgroups.DefaultPidsMax
		if s.Policy != nil && s.Policy.PidsMax > 0 {
			w.PidsMax = s.Policy.PidsMax
		}
	}
	return w, nil
}

func (b *Backend) createOrRestore(ctx context.Context, s driver.Spec, restore bool) (driver.Instance, error) {
	if restore && (s.Storage == "" || s.Storage == "local") {
		return driver.Instance{}, os.ErrNotExist
	}
	if !restore && s.ID == "" {
		var err error
		if s.ID, err = taskid.New(); err != nil {
			return driver.Instance{}, err
		}
	}
	w, err := b.prepare(ctx, s)
	if err != nil {
		return driver.Instance{}, err
	}
	if w.ImageLease != nil {
		defer w.ImageLease.Close()
	}
	network := "none"
	if w.Spec.Network == driver.NetEgress {
		network = "public"
	}
	if err = b.Manager.initialize(ctx, s.ID, w.Spec.Storage, network, s.Workspace, restore, w); err != nil {
		return driver.Instance{}, err
	}
	return b.Inspect(ctx, s.ID)
}

func (b *Backend) ResumePolicy(ctx context.Context, id, profile string, ref *workspace.Ref, p *policy.Policy) error {
	s := driver.Spec{ID: id, Driver: b.Kind, Mode: driver.ModeSession, Storage: profile, Workspace: ref, Policy: p}
	if err := driver.ApplyPolicy(&s); err != nil {
		return err
	}
	inst, err := b.Inspect(ctx, id)
	if errors.Is(err, os.ErrNotExist) {
		_, err = b.Restore(ctx, s)
		return err
	}
	if err != nil {
		return err
	}
	if inst.Spec.Policy.Digest() != s.PolicyDigest {
		return errors.New("restore policy differs from existing session")
	}
	return b.Resume(ctx, id, profile, ref)
}

func (b *Backend) Remove(ctx context.Context, id string, force bool) error {
	if force {
		if err := b.Stop(ctx, id); err != nil {
			return err
		}
	}
	return b.Manager.Lifecycle(ctx, "rm", id, "")
}

func (b *Backend) Inspect(ctx context.Context, id string) (driver.Instance, error) {
	t, err := b.Manager.Inspect(id)
	if err != nil {
		return driver.Instance{}, err
	}
	return b.instance(t), nil
}

func (b *Backend) List(ctx context.Context) ([]driver.Instance, error) {
	ts, err := b.Manager.List()
	if err != nil {
		return nil, err
	}
	out := make([]driver.Instance, len(ts))
	for i, t := range ts {
		out[i] = b.instance(t)
	}
	return out, nil
}

func (b *Backend) RunJob(ctx context.Context, s driver.Spec, streams driver.JobIO) (code int, err error) {
	s.Mode = driver.ModeJob
	if streams.WorkspaceDir != "" && b.Kind == driver.Container && s.RequiresDiskQuota() {
		return -1, errors.New("hard disk_gib requires a task-owned workspace")
	}
	inst, err := b.Create(ctx, s)
	if err != nil {
		return -1, err
	}
	defer func() { err = errors.Join(err, b.Remove(context.WithoutCancel(ctx), inst.ID, true)) }()
	if err = b.Start(ctx, inst.ID); err != nil {
		return -1, err
	}
	var res rpc.Result
	run := func(dir string) (bool, error) {
		var runErr error
		res, runErr = b.Manager.runJob(ctx, inst.ID, execution{stdin: streams.Stdin, workspace: dir, workdir: s.WorkingDir, stdout: streams.Stdout, stderr: streams.Stderr}, rpc.Request{Op: rpc.OpExec, Args: s.Args, Timeout: s.TimeoutSec})
		if errors.Is(ctx.Err(), context.Canceled) {
			return false, ctx.Err()
		}
		return !res.TimedOut, runErr
	}
	if b.Kind == driver.Container {
		err = isolation.WithJobWorkspace(ctx, streams.WorkspaceDir, b.Manager.dataPath(inst.ID), run)
	} else {
		_, err = run(streams.WorkspaceDir)
	}
	if err != nil {
		return -1, err
	}
	if res.TimedOut {
		return 124, nil
	}
	return res.ExitCode, nil
}

func (b *Backend) BindWarm(ctx context.Context, s driver.Spec) (err error) {
	if err = b.validateSpec(&s); err != nil {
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
	t.Workload.Spec, t.Workspace, t.State = s, s.Workspace, "binding"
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
		if _, err = m.adoptWorkspace(ctx, t, m.dataPath(s.ID), true); err != nil {
			return err
		}
	}
	t.State = "running"
	return save(m.path(s.ID), t)
}

var _ driver.Backend = (*Backend)(nil)
