package container

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/hejw/basalt/internal/cgroups"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container/isolation"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/registry"
	"github.com/hejw/basalt/internal/rpc"
	ctr "github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/sandbox/session"
	"github.com/hejw/basalt/internal/state"
	"github.com/hejw/basalt/internal/volume"
	"github.com/hejw/basalt/internal/workspace"
)

type Backend struct {
	Store    *state.Store
	Sessions *session.Backend
}

func capabilities() driver.Capabilities {
	return driver.Capabilities{Modes: []driver.Mode{driver.ModeService, driver.ModeSession, driver.ModeJob}, Networks: []driver.NetworkPolicy{driver.NetNone, driver.NetEgress, driver.NetBridge, driver.NetHost}, SupportsOCIImages: true, SupportsPortPublish: true, SupportsRootless: true, SupportsColdMigrate: true, SupportsPrivileged: true}
}

func New(st *state.Store, manager *session.Manager) *Backend {
	b := &Backend{Store: st}
	b.Sessions = &session.Backend{Manager: manager, Kind: driver.Container, Caps: capabilities(), Prepare: b.prepare, PinFork: b.pinFork}
	return b
}

func (b *Backend) Name() string                      { return driver.Container }
func (b *Backend) Capabilities() driver.Capabilities { return capabilities() }
func (b *Backend) IsolationMode() string             { return b.Sessions.IsolationMode() }
func (b *Backend) Doctor(ctx context.Context) error  { return b.Sessions.Doctor(ctx) }
func (b *Backend) Restore(ctx context.Context, s driver.Spec) (driver.Instance, error) {
	return b.Sessions.Restore(ctx, s)
}
func (b *Backend) ResumePolicy(ctx context.Context, id, profile string, ref *workspace.Ref, p *policy.Policy) error {
	return b.Sessions.ResumePolicy(ctx, id, profile, ref, p)
}
func (b *Backend) Resume(ctx context.Context, id, profile string, ref *workspace.Ref) error {
	return b.Sessions.Resume(ctx, id, profile, ref)
}
func (b *Backend) Sync(ctx context.Context, id string) error { return b.Sessions.Sync(ctx, id) }
func (b *Backend) Fork(ctx context.Context, parent string, children []string) error {
	return b.Sessions.Fork(ctx, parent, children)
}
func (b *Backend) Merge(ctx context.Context, child string) (*workspace.Report, error) {
	return b.Sessions.Merge(ctx, child)
}
func (b *Backend) Call(ctx context.Context, key string, r rpc.Request) (rpc.Result, error) {
	return b.Sessions.Call(ctx, key, r)
}

func (b *Backend) prepare(ctx context.Context, s driver.Spec) (*session.Workload, error) {
	w := &session.Workload{Spec: s}
	if s.Image == "" {
		return w, nil
	}
	store := image.NewStore(b.Store.Root)
	m, err := registry.Ensure(ctx, store, s.Image)
	if err != nil {
		return nil, err
	}
	lock, err := store.LockLayers(true)
	if err != nil {
		return nil, err
	}
	view, err := store.View(ctx, m)
	if err == nil {
		w.ImageRoot, w.ImageLayers, err = store.SandboxRoot(ctx, view, s.WritableRoot)
	}
	if err == nil {
		err = store.BindRoot(b.Sessions.Manager.TaskFile(s.ID))
	}
	if err != nil {
		lock.Close()
		return nil, err
	}
	w.ImageLease, w.ImageEnv, w.ImageDir = lock, m.Env, m.WorkingDir
	w.ImageArgs = append(slices.Clone(m.Entrypoint), m.Cmd...)
	return w, nil
}

func (b *Backend) servicePath(key string) string {
	return filepath.Join(b.Store.Root, "services", key, "spec.json")
}

func (b *Backend) service(key string) (driver.Spec, error) {
	var s driver.Spec
	if !id.Valid(key) {
		return s, os.ErrNotExist
	}
	if err := storage.ReadJSON(b.servicePath(key), &s); err != nil {
		return s, err
	}
	volumes := volume.NewStore(b.Store.Root)
	for i, m := range s.Mounts {
		if !m.Named && volumes.IsLegacySource(m.Source) {
			s.Mounts[i].Named = true
		}
	}
	return s, nil
}

// resolveRoute distinguishes a started container, an unstarted service spec, or a session.
func (b *Backend) resolveRoute(key string) (*state.Container, *driver.Spec, error) {
	c, err := b.Store.Load(key)
	if err == nil {
		return c, nil, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	s, err := b.service(key)
	if err == nil {
		return nil, &s, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	return nil, nil, nil
}

func (b *Backend) Create(ctx context.Context, s driver.Spec) (driver.Instance, error) {
	if err := driver.ApplyPolicy(&s); err != nil {
		return driver.Instance{}, err
	}
	s = s.WithDefaults()
	if err := driver.Validate(b.Name(), b.Capabilities(), s); err != nil {
		return driver.Instance{}, err
	}
	if s.Mode != driver.ModeService {
		return b.Sessions.Create(ctx, s)
	}
	if s.Rootless || s.Network == driver.NetEgress && s.Policy == nil {
		return driver.Instance{}, errors.New("use session or job mode for a rootless or egress workload")
	}
	if s.Template != "" {
		return driver.Instance{}, errors.New("container services use an OCI image or the host filesystem")
	}
	if s.Image != "" {
		if _, err := registry.Ensure(ctx, image.NewStore(b.Store.Root), s.Image); err != nil {
			return driver.Instance{}, err
		}
	}
	if s.ID == "" {
		var err error
		if s.ID, err = id.New(); err != nil {
			return driver.Instance{}, err
		}
	}
	s.Driver = b.Name()
	path := b.servicePath(s.ID)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return driver.Instance{}, err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return driver.Instance{}, err
	}
	if err := storage.WriteJSON(path, s, 0700, 0600); err != nil {
		os.RemoveAll(dir)
		return driver.Instance{}, err
	}
	return driver.Instance{ID: s.ID, Driver: b.Name(), Spec: s, State: taskstate.Created}, nil
}

func (b *Backend) RunService(ctx context.Context, spec ctr.ContainerSpec) (string, error) {
	if spec.Policy != nil {
		cpu, memory, err := cgroups.SandboxLimits(spec.CPU, spec.Memory)
		if err != nil {
			return "", err
		}
		s := driver.Spec{Mode: driver.ModeService, Driver: driver.Container, Image: spec.Image, Args: spec.Args,
			Env: spec.Env, Mounts: spec.Mounts, Ports: spec.Ports, Privileged: spec.Privileged, Capabilities: spec.Capabilities,
			CPUs: cpu, MemoryMiB: memory, Network: driver.NetworkPolicy(spec.NetworkMode), Policy: spec.Policy}
		if err = driver.ApplyPolicy(&s); err != nil {
			return "", err
		}
		if err = driver.Validate(driver.Container, b.Capabilities(), s); err != nil {
			return "", err
		}
		effective := containerSpec(s)
		spec.NetworkMode, spec.CPU, spec.Memory, spec.Policy = effective.NetworkMode, effective.CPU, effective.Memory, s.Policy
	}
	spec.Context = ctx
	return ctr.RunAt(b.Store, spec)
}

func (b *Backend) Start(ctx context.Context, key string) error {
	s, err := b.service(key)
	if errors.Is(err, os.ErrNotExist) {
		return b.Sessions.Start(ctx, key)
	}
	if err != nil {
		return err
	}
	lock, err := storage.Lock(filepath.Join(filepath.Dir(b.servicePath(key)), "lifecycle.lock"), false, 0700)
	if err != nil {
		return err
	}
	defer lock.Close()
	spec := containerSpec(s)
	spec.ID, spec.Detach = key, true
	_, err = b.RunService(ctx, spec)
	return err
}

func (b *Backend) pinFork(ids []string) (io.Closer, error) {
	store := image.NewStore(b.Store.Root)
	lock, err := store.LockLayers(true)
	if err != nil {
		return nil, err
	}
	for _, key := range ids {
		if err = store.BindRoot(b.Sessions.Manager.TaskFile(key)); err != nil {
			lock.Close()
			return nil, err
		}
	}
	return lock, nil
}

func (b *Backend) Stop(ctx context.Context, key string) error {
	c, s, err := b.resolveRoute(key)
	if err != nil {
		return err
	}
	if c != nil {
		return ctr.StopContainer(b.Store, key)
	}
	if s != nil {
		return nil
	}
	return b.Sessions.Stop(ctx, key)
}

func (b *Backend) Remove(ctx context.Context, key string, force bool) error {
	c, s, err := b.resolveRoute(key)
	if err != nil {
		return err
	}
	if c != nil {
		if err = ctr.RemoveContainer(b.Store, key, force); err != nil {
			return err
		}
		if id.Valid(key) {
			return os.RemoveAll(filepath.Dir(b.servicePath(key)))
		}
		return nil
	}
	if s != nil {
		return os.RemoveAll(filepath.Dir(b.servicePath(key)))
	}
	return b.Sessions.Remove(ctx, key, force)
}

func (b *Backend) InspectService(key string) (*state.Container, error) {
	c, err := b.Store.Load(key)
	if err != nil {
		return nil, err
	}
	return c, state.Refresh(c)
}

func (b *Backend) ListServices() ([]*state.Container, error) {
	cs, err := b.Store.List()
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		if err := state.Refresh(c); err != nil {
			return nil, err
		}
	}
	return cs, nil
}

func (b *Backend) Inspect(ctx context.Context, key string) (driver.Instance, error) {
	c, svc, err := b.resolveRoute(key)
	if err != nil {
		return driver.Instance{}, err
	}
	if c != nil {
		if err = state.Refresh(c); err != nil {
			return driver.Instance{}, err
		}
		s, err := b.service(key)
		if errors.Is(err, os.ErrNotExist) {
			s = driver.Spec{Mode: driver.ModeService, Driver: b.Name(), Image: c.Image, Args: c.Cmd, Name: c.Name}
		} else if err != nil {
			return driver.Instance{}, err
		}
		return driver.Instance{ID: key, Driver: b.Name(), Spec: s, State: c.Status, ExitCode: c.ExitCode}, nil
	}
	if svc != nil {
		return driver.Instance{ID: key, Driver: b.Name(), Spec: *svc, State: taskstate.Created}, nil
	}
	return b.Sessions.Inspect(ctx, key)
}

func (b *Backend) List(ctx context.Context) ([]driver.Instance, error) {
	out, err := b.Sessions.List(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := b.Store.List()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, c := range cs {
		v, e := b.Inspect(ctx, c.ID)
		if e != nil {
			return nil, e
		}
		seen[c.ID] = true
		out = append(out, v)
	}
	dirs, err := os.ReadDir(filepath.Join(b.Store.Root, "services"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, d := range dirs {
		if !d.IsDir() || seen[d.Name()] {
			continue
		}
		v, e := b.Inspect(ctx, d.Name())
		if e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, nil
}

func containerSpec(s driver.Spec) ctr.ContainerSpec {
	v := ctr.ContainerSpec{Name: s.Name, Image: s.Image, Args: s.Args, Env: s.Env, WorkingDir: s.WorkingDir, Mounts: s.Mounts, Ports: s.Ports, NetworkMode: string(s.Network), Privileged: s.Privileged, Capabilities: s.Capabilities, Policy: s.Policy, Tenant: s.Tenant, Owner: s.Owner}
	if s.CPUs > 0 {
		v.CPU = strconv.FormatFloat(s.CPUs, 'f', -1, 64)
	}
	if s.MemoryMiB > 0 {
		v.Memory = strconv.Itoa(s.MemoryMiB) + "m"
	}
	return v
}

func (b *Backend) RunJob(ctx context.Context, s driver.Spec, streams driver.JobIO) (code int, err error) {
	s.Mode = driver.ModeJob
	if err = driver.ApplyPolicy(&s); err != nil {
		return -1, err
	}
	s = s.WithDefaults()
	if err = driver.Validate(b.Name(), b.Capabilities(), s); err != nil {
		return -1, err
	}
	stageWorkspace := streams.WorkspaceDir != "" && s.Image != "" && s.Network == driver.NetNone && !s.Privileged && len(s.Mounts) == 0
	if stageWorkspace || s.DiskGiB > 0 || s.WritableRoot || s.Policy != nil || len(s.CacheMounts) > 0 || s.Rootless || s.Template != "" || s.Network == driver.NetEgress || os.Geteuid() != 0 {
		return b.Sessions.RunJob(ctx, s, streams)
	}
	if s.Image != "" {
		if _, err = registry.Ensure(ctx, image.NewStore(b.Store.Root), s.Image); err != nil {
			return -1, err
		}
	}
	if streams.WorkspaceDir != "" {
		if err = storage.PrivateStateRoot(b.Store.Root); err != nil {
			return -1, err
		}
	}
	err = isolation.WithJobWorkspace(ctx, streams.WorkspaceDir, b.Store.Root, func(dir string) (bool, error) {
		streams.WorkspaceDir = dir
		runCtx := ctx
		if s.TimeoutSec > 0 {
			var cancel context.CancelFunc
			runCtx, cancel = context.WithTimeout(ctx, time.Duration(s.TimeoutSec)*time.Second)
			defer cancel()
		}
		var timedOut bool
		var runErr error
		code, timedOut, runErr = b.runClassicJob(runCtx, s, streams)
		return !timedOut, runErr
	})
	if err != nil {
		return -1, err
	}
	return code, nil
}

func (b *Backend) runClassicJob(ctx context.Context, s driver.Spec, streams driver.JobIO) (code int, timedOut bool, err error) {
	spec := containerSpec(s)
	spec.Context, spec.Stdin = ctx, streams.Stdin
	spec.Stdout, spec.Stderr = cmp.Or(streams.Stdout, io.Discard), cmp.Or(streams.Stderr, io.Discard)
	if streams.WorkspaceDir != "" {
		spec.WorkingDir = cmp.Or(spec.WorkingDir, rpc.Workspace)
		spec.Mounts = append(slices.Clone(spec.Mounts), volume.Mount{Source: streams.WorkspaceDir, Target: spec.WorkingDir})
	}
	key, err := ctr.RunAt(b.Store, spec)
	if key != "" {
		defer func() { err = errors.Join(err, ctr.RemoveContainer(b.Store, key, true)) }()
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return -1, false, ctx.Err()
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return 124, true, nil
	}
	if err != nil {
		return -1, false, err
	}
	c, err := b.Store.Load(key)
	if err != nil {
		return -1, false, err
	}
	if c.ExitCode == nil {
		return -1, false, fmt.Errorf("container %s has no exit status", key)
	}
	return *c.ExitCode, false, nil
}

var _ driver.Backend = (*Backend)(nil)
