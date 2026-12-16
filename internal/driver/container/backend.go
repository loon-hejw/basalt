package container

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/hejw/likedocker/internal/cgroups"
	"github.com/hejw/likedocker/internal/core/id"
	"github.com/hejw/likedocker/internal/core/storage"
	"github.com/hejw/likedocker/internal/core/taskstate"
	"github.com/hejw/likedocker/internal/driver"
	"github.com/hejw/likedocker/internal/driver/container/isolation"
	"github.com/hejw/likedocker/internal/image"
	"github.com/hejw/likedocker/internal/policy"
	"github.com/hejw/likedocker/internal/registry"
	"github.com/hejw/likedocker/internal/rpc"
	ctr "github.com/hejw/likedocker/internal/runtime"
	"github.com/hejw/likedocker/internal/sandbox/session"
	"github.com/hejw/likedocker/internal/state"
	"github.com/hejw/likedocker/internal/volume"
	"github.com/hejw/likedocker/internal/workspace"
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

func (b *Backend) Name() string { return driver.Container }

func (b *Backend) Capabilities() driver.Capabilities { return capabilities() }

func (b *Backend) IsolationMode() string { return b.Sessions.IsolationMode() }

func (b *Backend) Doctor(ctx context.Context) error { return b.Sessions.Doctor(ctx) }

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
	if err != nil {
		lock.Close()
		return nil, err
	}
	w.ImageRoot, w.ImageLayers, err = store.SandboxRoot(ctx, view, s.WritableRoot)
	if err == nil {
		err = store.BindRoot(b.Sessions.Manager.TaskFile(s.ID))
	}
	if err != nil {
		lock.Close()
		return nil, err
	}
	w.ImageLease = lock
	w.ImageEnv = m.Env
	w.ImageDir = m.WorkingDir
	w.ImageArgs = append(append([]string{}, m.Entrypoint...), m.Cmd...)
	return w, err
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
		// Historical specs only recorded the resolved store identifier.
		if !m.Named && volumes.IsLegacySource(m.Source) {
			s.Mounts[i].Named = true
		}
	}
	return s, nil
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
		s.ID, err = id.New()
		if err != nil {
			return driver.Instance{}, err
		}
	}
	s.Driver = b.Name()
	path := b.servicePath(s.ID)
	if err := os.MkdirAll(filepath.Dir(filepath.Dir(path)), 0700); err != nil {
		return driver.Instance{}, err
	}
	dir := filepath.Dir(path)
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
			Env: spec.Env, Mounts: spec.Mounts, Ports: spec.Ports, Privileged: spec.Privileged, Capabilities: spec.Capabilities, CPUs: cpu,
			MemoryMiB: memory, Network: driver.NetworkPolicy(spec.NetworkMode), Policy: spec.Policy}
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
	spec.ID = key
	spec.Detach = true
	_, err = b.RunService(ctx, spec)
	return err
}

func (b *Backend) Restore(ctx context.Context, s driver.Spec) (driver.Instance, error) {
	return b.Sessions.Restore(ctx, s)
}

func (b *Backend) ResumePolicy(ctx context.Context, id, profile string, ref *workspace.Ref, p *policy.Policy) error {
	return b.Sessions.ResumePolicy(ctx, id, profile, ref, p)
}

func (b *Backend) Resume(ctx context.Context, id, profile string, ref *workspace.Ref) error {
	return b.Sessions.Resume(ctx, id, profile, ref)
}

func (b *Backend) Sync(ctx context.Context, id string) error {
	return b.Sessions.Sync(ctx, id)
}

func (b *Backend) Stop(ctx context.Context, key string) error {
	if _, err := b.Store.Load(key); err == nil {
		return ctr.StopContainer(b.Store, key)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := b.service(key); err == nil {
		return nil
	}
	return b.Sessions.Stop(ctx, key)
}

func (b *Backend) Remove(ctx context.Context, key string, force bool) error {
	if _, err := b.Store.Load(key); err == nil {
		if err = ctr.RemoveContainer(b.Store, key, force); err != nil {
			return err
		}
		if id.Valid(key) {
			return os.RemoveAll(filepath.Dir(b.servicePath(key)))
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := b.service(key); err == nil {
		return os.RemoveAll(filepath.Dir(b.servicePath(key)))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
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
	c, err := b.InspectService(key)
	if err == nil {
		s, err := b.service(key)
		if errors.Is(err, os.ErrNotExist) {
			s = driver.Spec{Mode: driver.ModeService, Driver: b.Name(), Image: c.Image, Args: c.Cmd, Name: c.Name}
		} else if err != nil {
			return driver.Instance{}, err
		}
		return driver.Instance{ID: key, Driver: b.Name(), Spec: s, State: c.Status, ExitCode: c.ExitCode}, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return driver.Instance{}, err
	}
	s, err := b.service(key)
	if err == nil {
		return driver.Instance{ID: key, Driver: b.Name(), Spec: s, State: taskstate.Created}, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return driver.Instance{}, err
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

func (b *Backend) Call(ctx context.Context, key string, r rpc.Request) (rpc.Result, error) {
	return b.Sessions.Call(ctx, key, r)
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
	// Pipeline stages share a caller-owned directory. The session runner maps
	// its owner consistently across stages, including after an image change.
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
		if err := storage.PrivateStateRoot(b.Store.Root); err != nil {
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
		var runErr error
		var timedOut bool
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
	spec.Context = ctx
	spec.Stdin, spec.Stdout, spec.Stderr = streams.Stdin, streams.Stdout, streams.Stderr
	if streams.WorkspaceDir != "" {
		if spec.WorkingDir == "" {
			spec.WorkingDir = rpc.Workspace
		}
		spec.Mounts = append(append([]volume.Mount{}, spec.Mounts...), volume.Mount{Source: streams.WorkspaceDir, Target: spec.WorkingDir})
	}
	if spec.Stdout == nil {
		spec.Stdout = io.Discard
	}
	if spec.Stderr == nil {
		spec.Stderr = io.Discard
	}
	key, err := ctr.RunAt(b.Store, spec)
	if key != "" {
		defer func() { err = errors.Join(err, ctr.RemoveContainer(b.Store, key, true)) }()
	}
	ctxErr := ctx.Err()
	if errors.Is(ctxErr, context.Canceled) {
		return -1, false, ctxErr
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) {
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
