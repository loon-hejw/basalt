package microvm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/egress"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/image/ext4"
	"github.com/hejw/basalt/internal/registry"
	"github.com/hejw/basalt/internal/rpc"
)

type Backend struct {
	Config  Config
	Images  *image.Store
	Managed bool
}

func (b *Backend) Name() string { return driver.MicroVM }

func (b *Backend) Capabilities() driver.Capabilities {
	return driver.Capabilities{Modes: []driver.Mode{driver.ModeSession, driver.ModeJob}, Networks: []driver.NetworkPolicy{driver.NetNone, driver.NetEgress}, SupportsOCIImages: true, KernelIsolation: true, SupportsColdMigrate: true}
}

func (b *Backend) Doctor(context.Context) error { return KVM() }

func (b *Backend) IsolationMode() string { return "firecracker" }

func (b *Backend) Create(ctx context.Context, s driver.Spec) (driver.Instance, error) {
	if s.Driver == "" {
		s.Driver = b.Name()
	}
	if err := driver.ApplyPolicy(&s); err != nil {
		return driver.Instance{}, err
	}
	if s.Policy != nil && len(s.Policy.Secrets) > 0 && s.Tenant == "" && s.Owner == "" {
		uid, err := OperatorUID()
		if err != nil {
			return driver.Instance{}, err
		}
		s.Tenant, s.Owner = "local", fmt.Sprintf("uid-%d", uid)
	}
	if err := egress.CheckCredentials(s.Policy, s.Tenant, s.Owner); err != nil {
		return driver.Instance{}, err
	}
	if s.WritableRoot && (!b.Config.GuestWritableRoot || !b.Config.GuestInit) {
		return driver.Instance{}, errors.New("writable_root requires an upgraded boot template with guest_init and guest_writable_root enabled")
	}
	if s.Policy != nil && !b.Config.GuestInit {
		return driver.Instance{}, errors.New("policy requires a guest_init capable template")
	}
	if len(s.CacheMounts) > 0 && !b.Config.GuestInit {
		return driver.Instance{}, errors.New("cache mounts require a guest_init capable template")
	}
	s = s.WithDefaults()
	if err := driver.Validate(b.Name(), b.Capabilities(), s); err != nil {
		return driver.Instance{}, err
	}
	if s.Template != "" && s.Template != "development" && s.Template != b.Config.TemplateVersion {
		return driver.Instance{}, fmt.Errorf("unknown trusted template %q", s.Template)
	}
	if s.CPUs != math.Trunc(s.CPUs) {
		return driver.Instance{}, errors.New("microVM vCPU count must be integral")
	}
	if s.CPUs == 0 {
		s.CPUs = 2
	}
	if s.MemoryMiB == 0 {
		s.MemoryMiB = 2048
	}
	if s.DiskGiB == 0 {
		s.DiskGiB = 8
	}
	if s.Storage == "" {
		names := make([]string, 0, len(b.Config.Profiles))
		for p := range b.Config.Profiles {
			names = append(names, p)
		}
		slices.Sort(names)
		if _, ok := b.Config.Profiles["nfs"]; ok {
			s.Storage = "nfs"
		} else if len(names) > 0 {
			s.Storage = names[0]
		} else {
			return driver.Instance{}, errors.New("microVM requires a configured storage profile")
		}
	}
	if err := KVM(); err != nil {
		return driver.Instance{}, fmt.Errorf("microVM requires KVM: %w", err)
	}
	if s.ID == "" {
		var err error
		s.ID, err = id.New()
		if err != nil {
			return driver.Instance{}, err
		}
	}
	var drive string
	if s.Image != "" {
		m, err := registry.Ensure(ctx, b.Images, s.Image)
		if err != nil {
			return driver.Instance{}, err
		}
		lease, err := b.Images.LockLayers(true)
		if err != nil {
			return driver.Instance{}, err
		}
		defer lease.Close()
		var mounts []string
		if s.Mode == driver.ModeJob && s.WorkingDir != "" && s.WorkingDir != "/" && s.WorkingDir != "/workspace" {
			mounts = []string{s.WorkingDir}
		}
		for _, m := range s.CacheMounts {
			mounts = append(mounts, m.Target())
		}
		if s.Policy != nil && (len(s.Policy.Secrets) > 0 || s.Tenant == driver.WarmPoolTenant) {
			mounts = append(mounts, "/run/basalt-trust")
		}
		drive, err = ext4.Materialize(ctx, b.Images, m, b.Config.TemplateVersion, mounts...)
		if err != nil {
			return driver.Instance{}, err
		}
		if s.Mode == driver.ModeJob && len(s.Args) == 0 {
			s.Args = append(append([]string{}, m.Entrypoint...), m.Cmd...)
		}
	}
	t, err := b.Config.createDisk(s.ID, s.Storage, int(s.CPUs), s.MemoryMiB, s.DiskGiB, s.Workspace, b.Managed, &s, drive)
	if err != nil {
		return driver.Instance{}, err
	}
	return vmInstance(t), nil
}

func vmInstance(t Task) driver.Instance {
	s := driver.Spec{ID: t.ID, Driver: driver.MicroVM, Mode: driver.ModeSession, CPUs: float64(t.CPUs), MemoryMiB: t.Memory, DiskGiB: t.Disk, Storage: t.Storage, Workspace: t.Workspace}
	if t.Spec != nil {
		s = *t.Spec
	}
	return driver.Instance{IsolationMode: "firecracker", ID: t.ID, ParentID: t.ForkParent, Driver: driver.MicroVM, State: t.State, Spec: s}
}

func (b *Backend) Start(ctx context.Context, key string) error {
	v, err := b.Inspect(ctx, key)
	if err != nil {
		return err
	}
	if v.State == taskstate.Running {
		// A shared disk can be running on a different worker. Only the local
		// supervisor can acknowledge an idempotent start on this host.
		if _, err := b.Call(ctx, key, rpc.Request{Op: rpc.OpWorkspaceEnabled}); err == nil {
			return nil
		}
	}
	return b.Config.Start(key)
}

func (b *Backend) Stop(ctx context.Context, key string) error {
	v, err := b.Inspect(ctx, key)
	if err != nil {
		return err
	}
	if v.State == taskstate.Stopped {
		return nil
	}
	return StopContext(ctx, key)
}

func (b *Backend) Remove(ctx context.Context, key string, force bool) error {
	if force {
		if err := b.Stop(ctx, key); err != nil {
			return err
		}
	}
	return b.Config.Remove(ctx, key)
}

func (b *Backend) Inspect(_ context.Context, key string) (driver.Instance, error) {
	st, t, err := b.Config.Find(key)
	if err != nil {
		return driver.Instance{}, err
	}
	st.Close()
	return vmInstance(t), nil
}

func (b *Backend) List(context.Context) ([]driver.Instance, error) {
	ts, err := b.Config.List()
	if err != nil {
		return nil, err
	}
	out := make([]driver.Instance, 0, len(ts))
	for _, t := range ts {
		out = append(out, vmInstance(t))
	}
	return out, nil
}

func (b *Backend) Install(ctx context.Context, key string, names []string) (rpc.Result, error) {
	if !id.Valid(key) {
		return rpc.Result{}, errors.New("invalid sandbox ID")
	}
	if err := rpc.ValidatePackages(names); err != nil {
		return rpc.Result{}, err
	}
	return rpc.Local(filepath.Join(netutil.RunDir, key, "control.sock")).Call(ctx, rpc.Request{Op: rpc.OpInstall, Args: names})
}

func (b *Backend) Call(ctx context.Context, key string, r rpc.Request) (rpc.Result, error) {
	return rpc.LocalTool(key)(ctx, r)
}

func (b *Backend) RunJob(ctx context.Context, s driver.Spec, streams driver.JobIO) (code int, err error) {
	s.Mode = driver.ModeJob
	v, err := b.Create(ctx, s)
	if err != nil {
		return -1, err
	}
	defer func() { err = errors.Join(err, b.Remove(context.WithoutCancel(ctx), v.ID, true)) }()
	if err = b.Start(ctx, v.ID); err != nil {
		return -1, err
	}
	path, err := netutil.ToolsSocket(v.ID)
	if err != nil {
		return -1, err
	}
	return rpc.Local(path).Stage().Run(ctx, rpc.StageCommand{Stdin: streams.Stdin, Args: v.Spec.Args, Env: s.Env, WorkingDir: s.WorkingDir, Timeout: s.TimeoutSec}, streams.WorkspaceDir, streams.Stdout, streams.Stderr)
}

func OpenBackend(config, root, exe string) (*Backend, error) {
	if config == "" {
		config = ConfigPath
	}
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return nil, err
		}
	}
	c, err := LoadConfigAt(config, SupervisorLauncher(exe, config))
	if err != nil {
		return nil, err
	}
	return &Backend{Config: c, Images: image.NewStore(root)}, nil
}

var _ driver.Backend = (*Backend)(nil)
