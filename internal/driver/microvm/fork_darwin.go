package microvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/preview"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

func (b *VZBackend) KernelDigest() (string, error) {
	f, err := os.Open(b.config.Kernel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func (b *VZBackend) TemplateVersion() string { return b.config.Version }
func (b *VZBackend) GuestSocket(key string) (string, error) {
	if !id.Valid(key) {
		return "", os.ErrInvalid
	}
	dir, err := vzSockets(key)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "guest.sock"), nil
}
func (b *VZBackend) PreviewTransport(key string) http.RoundTripper {
	return preview.Transport(func(ctx context.Context) (net.Conn, error) {
		p, err := b.GuestSocket(key)
		if err != nil {
			return nil, err
		}
		return (&net.Dialer{}).DialContext(ctx, "unix", p)
	})
}
func (b *VZBackend) branchView(ctx context.Context, key string) (*rpc.Client, error) {
	socket, err := b.GuestSocket(key)
	if err != nil {
		return nil, err
	}
	guest := rpc.Local(socket)
	jobs, err := guest.Call(ctx, rpc.Request{Op: rpc.OpProcessList})
	if err != nil {
		return nil, err
	}
	if err = rpc.CheckIdleProcesses(jobs); err != nil {
		return nil, err
	}
	if _, err = guest.Call(ctx, rpc.Request{Op: rpc.OpWorkspacePrepare}); err != nil {
		return nil, err
	}
	return guest, nil
}
func (b *VZBackend) WithForkView(ctx context.Context, key string, use func(workspace.View, string)) error {
	if !id.Valid(key) {
		return os.ErrInvalid
	}
	lock, err := branchLock(ctx, b.dir(key), false)
	if err != nil {
		return err
	}
	defer lock.Close()
	task, err := b.load(key)
	if err != nil {
		return err
	}
	spec := task.Instance.Spec
	if spec.Tenant == "" || spec.Tenant == driver.WarmPoolTenant || task.Instance.State != taskstate.Running {
		return errors.New("expected a running managed VZ session")
	}
	view, err := b.branchView(ctx, key)
	if err != nil {
		return err
	}
	base := ""
	if spec.ForkParent != "" {
		base = filepath.Join(b.dir(key), "fork-base.tar.gz")
	}
	use(view, base)
	return nil
}
func (b *VZBackend) Fork(ctx context.Context, parent string, children []string) error {
	if err := driver.ValidateFork(parent, children); err != nil {
		return err
	}
	lock, err := branchLock(ctx, b.dir(parent), false)
	if err != nil {
		return err
	}
	defer lock.Close()
	t, err := b.load(parent)
	if err != nil {
		return err
	}
	if t.Instance.Spec.Mode != driver.ModeSession || t.Instance.Spec.Tenant == driver.WarmPoolTenant {
		return errors.New("fork requires a tenant or local session")
	}
	running := t.Instance.State == taskstate.Running
	if !running && t.Instance.State != taskstate.Stopped {
		return errors.New("fork requires a running or stopped parent")
	}
	err = filetree.PublishBranches(filepath.Dir(b.dir(parent)), parent, children, func(key string) (bool, error) {
		v, e := b.load(key)
		if errors.Is(e, os.ErrNotExist) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		if v.Instance.Spec.ForkParent != parent {
			return false, fmt.Errorf("fork child %s already exists", key)
		}
		return true, nil
	}, func(stage string) (err error) {
		if !running {
			if err = b.Start(ctx, parent); err != nil {
				return err
			}
		}
		stopped := false
		defer func() {
			back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
			defer cancel()
			if running && stopped {
				err = errors.Join(err, b.Start(back, parent))
			} else if !running && !stopped {
				err = errors.Join(err, b.Stop(back, parent))
			}
		}()
		view, err := b.branchView(ctx, parent)
		if err != nil {
			return err
		}
		base := filepath.Join(stage, "fork-base.tar.gz")
		f, err := os.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, err = view.Export(ctx, f)
		if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
			return err
		}
		if err = b.Stop(ctx, parent); err != nil {
			return err
		}
		stopped = true
		writer, err := vzWriter(b.dir(parent))
		if err != nil {
			return err
		}
		defer writer.Close()
		for _, key := range children {
			if err = ctx.Err(); err != nil {
				return err
			}
			dir := filepath.Join(stage, key)
			if err = os.Mkdir(dir, 0700); err != nil {
				return err
			}
			disks := []string{"root.ext4"}
			if t.ImageDisk != "" {
				disks = append(disks, t.ImageDisk)
			}
			for _, name := range disks {
				if err = unix.Clonefile(filepath.Join(b.dir(parent), name), filepath.Join(dir, name), unix.CLONE_NOFOLLOW); err != nil {
					return err
				}
			}
			if err = os.Link(base, filepath.Join(dir, "fork-base.tar.gz")); err != nil {
				return err
			}
			child := t
			child.Instance.State = taskstate.Stopped
			child.Instance.ID, child.Instance.ParentID = key, parent
			child.Instance.Spec.ID, child.Instance.Spec.ForkParent = key, parent
			if err = saveVZ(dir, child); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, key := range children {
		if err = b.Start(ctx, key); err != nil {
			return err
		}
	}
	return nil
}
func (b *VZBackend) Merge(ctx context.Context, child string) (report *workspace.Report, err error) {
	t, err := b.load(child)
	if err != nil {
		return nil, err
	}
	parent := t.Instance.Spec.ForkParent
	if !id.Valid(parent) {
		return nil, workspace.ErrNotFork
	}
	keys := []string{parent, child}
	slices.Sort(keys)
	for _, key := range keys {
		lock, e := branchLock(ctx, b.dir(key), false)
		if e != nil {
			return nil, e
		}
		defer lock.Close()
	}
	p, err := b.load(parent)
	if err != nil {
		return nil, err
	}
	if p.Instance.State != taskstate.Running || p.Instance.Spec.Tenant != t.Instance.Spec.Tenant || p.Instance.Spec.Owner != t.Instance.Spec.Owner {
		return nil, errors.New("merge requires the running parent with the same owner")
	}
	if t.Instance.State != taskstate.Running && t.Instance.State != taskstate.Stopped {
		return nil, fmt.Errorf("cannot merge VZ sandbox in state %s", t.Instance.State)
	}
	if t.Instance.State == taskstate.Stopped {
		if err = b.Start(ctx, child); err != nil {
			return nil, err
		}
		defer func() { err = errors.Join(err, b.Stop(context.WithoutCancel(ctx), child)) }()
	}
	pv, err := b.branchView(ctx, parent)
	if err != nil {
		return nil, err
	}
	cv, err := b.branchView(ctx, child)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(b.dir(child), "fork-base.tar.gz"))
	if err != nil {
		return nil, err
	}
	return workspace.MergeFork(ctx, f, cv, pv)
}
