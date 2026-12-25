//go:build linux || darwin

package microvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/image/ext4"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/registry"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

func seq(fns ...func() error) error {
	for _, fn := range fns {
		if err := fn(); err != nil {
			return err
		}
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), err
}

func pollUntil(ctx context.Context, interval time.Duration, fn func() (bool, error)) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if done, err := fn(); err != nil || done {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func branchLock(ctx context.Context, dir string, shared bool) (*os.File, error) {
	mode := unix.LOCK_EX
	if shared {
		mode = unix.LOCK_SH
	}
	var locked *os.File
	return locked, pollUntil(ctx, 40*time.Millisecond, func() (bool, error) {
		f, err := os.OpenFile(filepath.Join(dir, "branch.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return false, err
		}
		if err = unix.Flock(int(f.Fd()), mode|unix.LOCK_NB); err == nil {
			locked = f
			return true, nil
		}
		f.Close()
		if shared || !errors.Is(err, unix.EWOULDBLOCK) {
			return false, fmt.Errorf("acquire fork lease: %w", err)
		}
		return false, nil
	})
}

func exportForkBase(ctx context.Context, view workspace.View, basePath string) error {
	f, err := os.OpenFile(basePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = view.Export(ctx, f)
	return errors.Join(err, f.Sync(), f.Close())
}

func sendControl[Req, Res any](ctx context.Context, closing <-chan struct{}, ch chan<- Req, req Req, reply <-chan Res, closedErr error) (Res, error) {
	var zero Res
	select {
	case ch <- req:
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-closing:
		return zero, closedErr
	}
	select {
	case res := <-reply:
		return res, nil
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-closing:
		return zero, closedErr
	}
}

func materializeOCI(ctx context.Context, store *image.Store, s *driver.Spec, templateVersion string) (string, error) {
	m, err := registry.Ensure(ctx, store, s.Image)
	if err != nil {
		return "", err
	}
	lease, err := store.LockLayers(true)
	if err != nil {
		return "", err
	}
	defer lease.Close()
	var mounts []string
	if s.Mode == driver.ModeJob && s.WorkingDir != "" && s.WorkingDir != "/" && s.WorkingDir != "/workspace" {
		mounts = []string{s.WorkingDir}
	}
	for _, c := range s.CacheMounts {
		mounts = append(mounts, c.Target())
	}
	if s.Policy != nil && (len(s.Policy.Secrets) > 0 || s.Tenant == driver.WarmPoolTenant) {
		mounts = append(mounts, "/run/basalt-trust")
	}
	drive, err := ext4.Materialize(ctx, store, m, templateVersion, mounts...)
	if err != nil {
		return "", err
	}
	if s.Mode == driver.ModeJob && len(s.Args) == 0 {
		s.Args = append(slices.Clone(m.Entrypoint), m.Cmd...)
	}
	return drive, nil
}

func runMicroVMJob(ctx context.Context, b driver.Backend, s driver.Spec, streams driver.JobIO, socketPath func(string) (string, error)) (code int, err error) {
	s.Mode = driver.ModeJob
	v, err := b.Create(ctx, s)
	if err != nil {
		return -1, err
	}
	defer func() { err = errors.Join(err, b.Remove(context.WithoutCancel(ctx), v.ID, true)) }()
	if err = b.Start(ctx, v.ID); err != nil {
		return -1, err
	}
	sock, err := socketPath(v.ID)
	if err != nil {
		return -1, err
	}
	return rpc.Local(sock).Stage().Run(ctx, rpc.StageCommand{
		Stdin: streams.Stdin, Args: v.Spec.Args, Env: s.Env, WorkingDir: s.WorkingDir, Timeout: s.TimeoutSec,
	}, streams.WorkspaceDir, streams.Stdout, streams.Stderr)
}

func pushGuestPolicy(guest *rpc.Client, p *policy.Policy, ca []byte) error {
	payload, err := json.Marshal(rpc.GuestPolicy{Policy: p, CA: ca})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err = guest.Call(ctx, rpc.Request{Op: rpc.OpPolicy, Data: payload}); err != nil {
		return fmt.Errorf("configure guest policy: %w", err)
	}
	return nil
}

type branchInfo struct {
	state, forkParent, tenant, owner string
	canFork, canView, warm           bool
}

type branchDriver struct {
	rootDir       string
	taskDir       func(string) string
	load          func(string) (branchInfo, error)
	view          func(context.Context, string) (workspace.View, error)
	checkIdle     func(context.Context, string) error
	start, stop   func(context.Context, string) error
	cloneChildren func(ctx context.Context, stage, parent, base string, children []string) error
	startChild    func(context.Context, string) error
	requireOwner  bool
	stopTimeout   time.Duration
}

func withForkView(ctx context.Context, d branchDriver, key string, use func(workspace.View, string)) error {
	if !id.Valid(key) {
		return os.ErrInvalid
	}
	lock, err := branchLock(ctx, d.taskDir(key), false)
	if err != nil {
		return err
	}
	defer lock.Close()
	info, err := d.load(key)
	if err != nil {
		return err
	}
	if !info.canView || info.state != taskstate.Running {
		return errors.New("expected a running managed VM")
	}
	if d.checkIdle != nil {
		if err = d.checkIdle(ctx, key); err != nil {
			return err
		}
	}
	view, err := d.view(ctx, key)
	if err != nil {
		return err
	}
	base := ""
	if info.forkParent != "" {
		base = filepath.Join(d.taskDir(key), "fork-base.tar.gz")
	}
	use(view, base)
	return nil
}

func forkWith(ctx context.Context, d branchDriver, parent string, children []string) error {
	if err := driver.ValidateFork(parent, children); err != nil {
		return err
	}
	lock, err := branchLock(ctx, d.taskDir(parent), false)
	if err != nil {
		return err
	}
	defer lock.Close()
	info, err := d.load(parent)
	if err != nil {
		return err
	}
	running := info.state == taskstate.Running
	if !info.canFork || (!running && info.state != taskstate.Stopped) {
		return errors.New("fork requires a running or stopped session")
	}
	if running && d.checkIdle != nil {
		if err = d.checkIdle(ctx, parent); err != nil {
			return err
		}
	}
	err = filetree.PublishBranches(d.rootDir, parent, children, func(child string) (bool, error) {
		other, e := d.load(child)
		if errors.Is(e, os.ErrNotExist) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		if other.forkParent != parent {
			return false, fmt.Errorf("fork child %s already exists", child)
		}
		return true, nil
	}, func(stage string) (err error) {
		if !running {
			if err = d.start(ctx, parent); err != nil {
				return err
			}
		}
		stopped := false
		defer func() {
			back := context.WithoutCancel(ctx)
			if d.stopTimeout > 0 {
				var cancel context.CancelFunc
				back, cancel = context.WithTimeout(back, d.stopTimeout)
				defer cancel()
			}
			if running && stopped {
				err = errors.Join(err, d.start(back, parent))
			} else if !running && !stopped {
				err = errors.Join(err, d.stop(back, parent))
			}
		}()
		view, err := d.view(ctx, parent)
		if err != nil {
			return err
		}
		base := filepath.Join(stage, "fork-base.tar.gz")
		if err = seq(func() error { return exportForkBase(ctx, view, base) }, func() error { return d.stop(ctx, parent) }); err != nil {
			return err
		}
		stopped = true
		return d.cloneChildren(ctx, stage, parent, base, children)
	})
	if err != nil {
		return err
	}
	for _, child := range children {
		if err = d.startChild(ctx, child); err != nil {
			return fmt.Errorf("start fork %s: %w", child, err)
		}
	}
	return nil
}

func mergeWith(ctx context.Context, d branchDriver, child string) (report *workspace.Report, err error) {
	info, err := d.load(child)
	if err != nil {
		return nil, err
	}
	parent := info.forkParent
	if !id.Valid(parent) {
		return nil, workspace.ErrNotFork
	}
	keys := []string{parent, child}
	slices.Sort(keys)
	for _, key := range keys {
		lock, e := branchLock(ctx, d.taskDir(key), false)
		if e != nil {
			return nil, e
		}
		defer lock.Close()
	}
	p, err := d.load(parent)
	if err != nil {
		return nil, err
	}
	if info, err = d.load(child); err != nil {
		return nil, err
	}
	if p.warm || p.state != taskstate.Running || (d.requireOwner && (p.tenant != info.tenant || p.owner != info.owner)) {
		return nil, errors.New("merge requires the running parent")
	}
	if info.warm || (info.state != taskstate.Running && info.state != taskstate.Stopped) {
		return nil, fmt.Errorf("cannot merge sandbox in state %s", info.state)
	}
	if info.state == taskstate.Stopped {
		if err = d.start(ctx, child); err != nil {
			return nil, err
		}
		defer func() { err = errors.Join(err, d.stop(context.WithoutCancel(ctx), child)) }()
	}
	base, err := os.Open(filepath.Join(d.taskDir(child), "fork-base.tar.gz"))
	if err != nil {
		return nil, err
	}
	if d.checkIdle != nil {
		for _, key := range []string{parent, child} {
			if err = d.checkIdle(ctx, key); err != nil {
				base.Close()
				return nil, err
			}
		}
	}
	pv, e1 := d.view(ctx, parent)
	cv, e2 := d.view(ctx, child)
	if err = errors.Join(e1, e2); err != nil {
		base.Close()
		return nil, err
	}
	return workspace.MergeFork(ctx, base, cv, pv)
}
