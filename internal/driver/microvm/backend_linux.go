package microvm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/egress"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/preview"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
)

type Backend struct {
	Config  Config
	Images  *image.Store
	Managed bool
}

func controlClient(key string) *rpc.Client {
	return rpc.Local(filepath.Join(netutil.RunDir, key, "control.sock"))
}
func (b *Backend) Name() string          { return driver.MicroVM }
func (b *Backend) IsolationMode() string { return "firecracker" }
func (b *Backend) Doctor(context.Context) error { return KVM() }
func (b *Backend) Capabilities() driver.Capabilities {
	return driver.Capabilities{Modes: []driver.Mode{driver.ModeSession, driver.ModeJob}, Networks: []driver.NetworkPolicy{driver.NetNone, driver.NetEgress}, SupportsOCIImages: true, KernelIsolation: true, SupportsColdMigrate: true}
}
func (b *Backend) Call(ctx context.Context, key string, r rpc.Request) (rpc.Result, error) {
	return rpc.LocalTool(key)(ctx, r)
}
func (b *Backend) RunJob(ctx context.Context, s driver.Spec, streams driver.JobIO) (int, error) {
	return runMicroVMJob(ctx, b, s, streams, netutil.ToolsSocket)
}

func (b *Backend) Create(ctx context.Context, s driver.Spec) (driver.Instance, error) {
	s.Driver = cmp.Or(s.Driver, b.Name())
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
	if (s.Policy != nil || len(s.CacheMounts) > 0) && !b.Config.GuestInit {
		return driver.Instance{}, errors.New("policy and cache mounts require a guest_init capable template")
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
	s.CPUs, s.MemoryMiB, s.DiskGiB = cmp.Or(s.CPUs, 2), cmp.Or(s.MemoryMiB, 2048), cmp.Or(s.DiskGiB, 8)
	if s.Storage == "" {
		names := slices.Sorted(maps.Keys(b.Config.Profiles))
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
		if s.ID, err = id.New(); err != nil {
			return driver.Instance{}, err
		}
	}
	var drive string
	if s.Image != "" {
		var err error
		if drive, err = materializeOCI(ctx, b.Images, &s, b.Config.TemplateVersion); err != nil {
			return driver.Instance{}, err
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
		if _, err := b.Call(ctx, key, rpc.Request{Op: rpc.OpWorkspaceEnabled}); err == nil {
			return nil
		}
	}
	return b.Config.Start(key)
}

func (b *Backend) Stop(ctx context.Context, key string) error {
	if v, err := b.Inspect(ctx, key); err != nil || v.State == taskstate.Stopped {
		return err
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
	out := make([]driver.Instance, len(ts))
	for i, t := range ts {
		out[i] = vmInstance(t)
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
	return controlClient(key).Call(ctx, rpc.Request{Op: rpc.OpInstall, Args: names})
}

func OpenBackend(config, root, exe string) (*Backend, error) {
	config = cmp.Or(config, ConfigPath)
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return nil, err
		}
	}
	c, err := LoadConfigAt(config, SupervisorLauncher(exe, config))
	if err != nil {
		return nil, err
	}
	return &Backend{Config: c, Images: image.NewStore(root)}, nil
}

func (c Config) PreviewTransport(key string) http.RoundTripper {
	return preview.Transport(func(ctx context.Context) (net.Conn, error) {
		if !id.Valid(key) {
			return nil, os.ErrInvalid
		}
		return guestDial(filepath.Join(newMachine(key, c.VM).jail, "v.sock"))(ctx)
	})
}

func (s *supervisor) withBranchLease(next rpc.Handler) rpc.Handler {
	return func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
		f, err := branchLock(ctx, s.store.task(s.task.ID), !r.IsWorkspace())
		if err != nil {
			return rpc.Result{}, err
		}
		defer f.Close()
		return next(ctx, r)
	}
}

func (s *supervisor) branchWorkspace(w http.ResponseWriter, r *http.Request) {
	if _, err := s.machine.guest.Call(r.Context(), rpc.Request{Op: rpc.OpWorkspacePrepare}); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	s.machine.guest.ForwardWorkspace(w, r)
}

func checkBranchIdle(ctx context.Context, id string) error {
	if _, err := controlClient(id).Call(ctx, rpc.Request{Op: "branch_process_idle"}); err != nil && err.Error() != "expected stop" {
		return err
	}
	return nil
}

func (t Task) warmMember() bool {
	return t.Binding || t.Spec != nil && t.Spec.Tenant == driver.WarmPoolTenant
}

func (b *Backend) branch(s *Store) branchDriver {
	return branchDriver{
		rootDir: s.path, taskDir: s.task, checkIdle: checkBranchIdle, startChild: b.Start,
		view:  func(_ context.Context, id string) (workspace.View, error) { return controlClient(id), nil },
		start: func(_ context.Context, id string) error { return b.Config.Start(id) },
		stop:  func(_ context.Context, id string) error { return Stop(id) },
		load: func(id string) (branchInfo, error) {
			t, err := s.load(id)
			if err != nil {
				return branchInfo{}, err
			}
			warm := t.warmMember()
			return branchInfo{
				state: t.State, forkParent: t.ForkParent, warm: warm,
				canFork: !warm && (t.Spec == nil || t.Spec.Mode == driver.ModeSession),
				canView: !warm && t.ClusterManaged,
			}, nil
		},
		cloneChildren: func(ctx context.Context, stage, parent, base string, children []string) error {
			disk, writer, err := s.claim(parent)
			if err != nil {
				return err
			}
			defer writer.Close()
			files := []string{"root.ext4"}
			if disk.ImageKey != "" {
				files = append(files, "image.ext4")
			}
			for _, child := range children {
				if err = ctx.Err(); err != nil {
					return err
				}
				dir := filepath.Join(stage, child)
				if err = os.Mkdir(dir, 0700); err != nil {
					return err
				}
				for _, name := range files {
					mode := os.FileMode(0660)
					if name == "image.ext4" {
						mode = 0440
					}
					if err = b.Config.copyDisk(filepath.Join(s.task(parent), name), filepath.Join(dir, name), mode); err != nil {
						return err
					}
				}
				t := disk
				t.ID, t.ForkParent, t.Created = child, parent, time.Now().UTC()
				if t.Spec != nil {
					sp := *t.Spec
					sp.ID, sp.ForkParent = child, parent
					t.Spec = &sp
				}
				if err = seq(
					func() error { return os.Link(base, filepath.Join(dir, "fork-base.tar.gz")) },
					func() error { return os.WriteFile(filepath.Join(dir, "writer.lock"), nil, 0600) },
					func() error { return save(dir, t) },
				); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func (b *Backend) Fork(ctx context.Context, parent string, children []string) error {
	if err := driver.ValidateFork(parent, children); err != nil {
		return err
	}
	s, _, err := b.Config.Find(parent)
	if err != nil {
		return err
	}
	defer s.Close()
	return forkWith(ctx, b.branch(s), parent, children)
}

func (b *Backend) Merge(ctx context.Context, child string) (*workspace.Report, error) {
	s, _, err := b.Config.Find(child)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return mergeWith(ctx, b.branch(s), child)
}

func (b *Backend) WithForkView(ctx context.Context, id string, use func(workspace.View, string)) error {
	s, _, err := b.Config.Find(id)
	if err != nil {
		return err
	}
	defer s.Close()
	return withForkView(ctx, b.branch(s), id, use)
}

var _ driver.Backend = (*Backend)(nil)
