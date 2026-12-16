package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/cgroups"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container/isolation"
	"github.com/hejw/basalt/internal/egress"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
)

// Backend shares the durable workspace and snapshot lifecycle between Seatbelt and Linux sessions.
type Backend struct {
	Manager *Manager
	Kind    string
	Caps    driver.Capabilities
	PinFork func([]string) (io.Closer, error)
	Prepare func(context.Context, driver.Spec) (*Workload, error)
}

func (b *Backend) Name() string { return b.Kind }

func (b *Backend) Capabilities() driver.Capabilities { return b.Caps }

func (b *Backend) IsolationMode() string { return b.Manager.isolation }

func (b *Backend) Doctor(ctx context.Context) error { return b.Manager.Doctor(ctx) }

func (b *Backend) instance(t Task) driver.Instance {
	s := driver.Spec{Driver: b.Kind, Mode: driver.ModeSession, Storage: t.Storage, Workspace: t.Workspace, Network: driver.NetNone}
	if t.Network == "public" {
		s.Network = driver.NetEgress
	}
	if t.Workload != nil {
		s = t.Workload.Spec
	}
	mode := b.Manager.isolation
	if t.Workload != nil && t.Workload.Isolation != "" {
		mode = t.Workload.Isolation
	}
	return driver.Instance{IsolationMode: mode, ID: t.ID, ParentID: t.ForkParent, Spec: s, Driver: b.Kind, State: t.State}
}

func (b *Backend) prepare(ctx context.Context, s driver.Spec) (*Workload, error) {
	if s.Driver == "" {
		s.Driver = b.Kind
	}
	if err := driver.ApplyPolicy(&s); err != nil {
		return nil, err
	}
	if err := egress.CheckCredentials(s.Policy, s.Tenant, s.Owner); err != nil {
		return nil, err
	}
	if err := driver.Validate(b.Kind, b.Caps, s); err != nil {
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
	if s.Storage == "" {
		s.Storage = "local"
	}
	if s.Network == "" {
		s.Network = driver.NetNone
	}
	w := &Workload{Spec: s}
	if b.Prepare != nil {
		var err error
		w, err = b.Prepare(ctx, s)
		if err != nil {
			return nil, err
		}
	}
	if err := b.Manager.chooseIsolation(ctx, w); err != nil {
		if w.ImageLease != nil {
			w.ImageLease.Close()
		}
		return nil, err
	}
	// A per-task process limit requires a delegated cgroup on the shared-UID runner.
	explicitQuota := s.CPUs > 0 || s.MemoryMiB > 0 || s.Policy != nil && s.Policy.PidsMax > 0
	if b.Kind == driver.Container && (w.Isolation != "landlock" || explicitQuota || os.Getenv("BASALT_CGROUP_ROOT") != "") {
		w.PidsMax = cgroups.DefaultPidsMax
		if p := s.Policy; p != nil && p.PidsMax > 0 {
			w.PidsMax = p.PidsMax
		}
	}
	return w, nil
}

func (b *Backend) Create(ctx context.Context, s driver.Spec) (driver.Instance, error) {
	var err error
	if s.ID == "" {
		s.ID, err = taskid.New()
		if err != nil {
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
	if err = b.Manager.CreateAssigned(ctx, s.ID, w.Spec.Storage, network, s.Workspace, w); err != nil {
		return driver.Instance{}, err
	}
	return b.Inspect(ctx, s.ID)
}

func (b *Backend) Start(ctx context.Context, id string) error {
	return b.Manager.Lifecycle(ctx, "start", id, "")
}

func (b *Backend) Sync(ctx context.Context, id string) error {
	return b.Manager.Lifecycle(ctx, "sync", id, "")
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

func (b *Backend) Resume(ctx context.Context, id, storage string, ref *workspace.Ref) error {
	return b.Manager.StartWorkspace(ctx, id, storage, ref)
}

func (b *Backend) Stop(ctx context.Context, id string) error {
	return b.Manager.Lifecycle(ctx, "stop", id, "")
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
	out := make([]driver.Instance, 0, len(ts))
	for _, t := range ts {
		out = append(out, b.instance(t))
	}
	return out, nil
}

func (b *Backend) Call(ctx context.Context, id string, r rpc.Request) (rpc.Result, error) {
	return b.Manager.Call(ctx, id, r)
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

func (b *Backend) Restore(ctx context.Context, s driver.Spec) (driver.Instance, error) {
	if s.Storage == "" || s.Storage == "local" {
		return driver.Instance{}, os.ErrNotExist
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
	if err = b.Manager.RestoreAssigned(ctx, s.ID, s.Storage, network, s.Workspace, w); err != nil {
		return driver.Instance{}, err
	}
	return b.Inspect(ctx, s.ID)
}

var _ driver.Backend = (*Backend)(nil)
