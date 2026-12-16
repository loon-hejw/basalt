package microvm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
)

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

func branchView(id string) *rpc.Client {
	return rpc.Local(filepath.Join(netutil.RunDir, id, "control.sock"))
}

func checkBranchIdle(ctx context.Context, id string) error {
	_, err := branchView(id).Call(ctx, rpc.Request{Op: "branch_process_idle"})
	if err != nil && err.Error() == "expected stop" {
		return nil
	}
	return err
}

func (t Task) warmMember() bool {
	return t.Binding || t.Spec != nil && t.Spec.Tenant == driver.WarmPoolTenant
}

func (b *Backend) Fork(ctx context.Context, parent string, children []string) error {
	if err := driver.ValidateFork(parent, children); err != nil {
		return err
	}
	s, t, err := b.Config.Find(parent)
	if err != nil {
		return err
	}
	defer s.Close()
	f, err := branchLock(ctx, s.task(parent), false)
	if err != nil {
		return err
	}
	defer f.Close()
	t, err = s.load(parent)
	if err != nil {
		return err
	}
	if t.warmMember() || t.Spec != nil && t.Spec.Mode != driver.ModeSession || t.State != taskstate.Running && t.State != taskstate.Stopped {
		return errors.New("fork requires a running or stopped session")
	}
	if t.State == taskstate.Running {
		if err := checkBranchIdle(ctx, parent); err != nil {
			return err
		}
	}
	err = filetree.PublishBranches(s.path, parent, children, func(child string) (bool, error) {
		other, e := s.load(child)
		if errors.Is(e, fs.ErrNotExist) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		if other.ForkParent != parent {
			return false, fmt.Errorf("fork child %s already exists", child)
		}
		return true, nil
	}, func(stage string) (err error) {
		if t.State == taskstate.Stopped {
			if err = b.Config.Start(parent); err != nil {
				return err
			}
		}
		stopped := false
		defer func() {
			if t.State == taskstate.Running && stopped {
				err = errors.Join(err, b.Config.Start(parent))
			} else if t.State == taskstate.Stopped && !stopped {
				err = errors.Join(err, Stop(parent))
			}
		}()
		base := filepath.Join(stage, "fork-base.tar.gz")
		out, e := os.OpenFile(base, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return e
		}
		_, e = branchView(parent).Export(ctx, out)
		if e = errors.Join(e, out.Sync(), out.Close()); e != nil {
			return e
		}
		if err = Stop(parent); err != nil {
			return err
		}
		stopped = true
		disk, writer, e := s.claim(parent)
		if e != nil {
			return e
		}
		defer writer.Close()
		for _, child := range children {
			if err = ctx.Err(); err != nil {
				return err
			}
			if err = b.copyForkDisk(s, stage, disk, child, base); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, child := range children {
		if err = b.Start(ctx, child); err != nil {
			return fmt.Errorf("start fork %s: %w", child, err)
		}
	}
	return nil
}

func (b *Backend) copyForkDisk(s *Store, stage string, parent Task, child, base string) error {
	dir := filepath.Join(stage, child)
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	files := []string{"root.ext4"}
	if parent.ImageKey != "" {
		files = append(files, "image.ext4")
	}
	for _, name := range files {
		dst := filepath.Join(dir, name)
		if err := b.Config.runTool("cp", "--sparse=always", "--reflink=auto", "--", filepath.Join(s.task(parent.ID), name), dst); err != nil {
			return err
		}
		info, err := os.Stat(dst)
		if err != nil {
			return err
		}
		stat := info.Sys().(*syscall.Stat_t)
		if stat.Gid != vmmUID {
			if err = os.Chown(dst, -1, vmmUID); err != nil {
				return err
			}
		}
		mode := os.FileMode(0660)
		if name == "image.ext4" {
			mode = 0440
		}
		if err = os.Chmod(dst, mode); err != nil {
			return err
		}
		if err = syncPath(dst); err != nil {
			return err
		}
	}
	if err := os.Link(base, filepath.Join(dir, "fork-base.tar.gz")); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "writer.lock"), nil, 0600); err != nil {
		return err
	}
	t := parent
	t.ID, t.ForkParent, t.Created = child, parent.ID, time.Now().UTC()
	if t.Spec != nil {
		s := *t.Spec
		s.ID, s.ForkParent = child, parent.ID
		t.Spec = &s
	}
	return save(dir, t)
}

func (b *Backend) Merge(ctx context.Context, child string) (report *workspace.Report, err error) {
	s, t, err := b.Config.Find(child)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	if t.ForkParent == "" {
		return nil, workspace.ErrNotFork
	}
	ids := []string{t.ForkParent, child}
	slices.Sort(ids)
	for _, id := range ids {
		f, e := branchLock(ctx, s.task(id), false)
		if e != nil {
			return nil, e
		}
		defer f.Close()
	}
	p, err := s.load(t.ForkParent)
	if err != nil {
		return nil, err
	}
	if p.warmMember() || p.State != taskstate.Running {
		return nil, errors.New("merge requires the parent to be running locally")
	}
	t, err = s.load(child)
	if err != nil {
		return nil, err
	}
	if t.warmMember() {
		return nil, errors.New("cannot merge a warm pool member")
	}
	if t.State == taskstate.Stopped {
		if err = b.Config.Start(child); err != nil {
			return nil, err
		}
		defer func() { err = errors.Join(err, Stop(child)) }()
	} else if t.State != taskstate.Running {
		return nil, errors.New("merge requires a running or stopped child")
	}
	base, err := os.Open(filepath.Join(s.task(child), "fork-base.tar.gz"))
	if err != nil {
		return nil, err
	}
	for _, id := range []string{p.ID, child} {
		if err := checkBranchIdle(ctx, id); err != nil {
			base.Close()
			return nil, err
		}
	}
	return workspace.MergeFork(ctx, base, branchView(child), branchView(p.ID))
}

func (b *Backend) WithForkView(ctx context.Context, id string, use func(workspace.View, string)) error {
	s, t, err := b.Config.Find(id)
	if err != nil {
		return err
	}
	defer s.Close()
	f, err := branchLock(ctx, s.task(id), false)
	if err != nil {
		return err
	}
	defer f.Close()
	t, err = s.load(id)
	if err != nil {
		return err
	}
	if t.warmMember() || !t.ClusterManaged || t.State != taskstate.Running {
		return errors.New("expected a running managed VM")
	}
	base := ""
	if t.ForkParent != "" {
		base = filepath.Join(s.task(id), "fork-base.tar.gz")
	}
	if err := checkBranchIdle(ctx, id); err != nil {
		return err
	}
	use(branchView(id), base)
	return nil
}
