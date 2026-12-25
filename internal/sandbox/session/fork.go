//go:build darwin || linux

package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

func (m *Manager) forkView(t Task) workspace.View {
	if t.Workspace != nil {
		return m.slot(t.ID)
	}
	return workspace.Directory(filepath.Join(m.dataPath(t.ID), "workspace"))
}

func (b *Backend) Fork(ctx context.Context, parent string, children []string) error {
	if err := driver.ValidateFork(parent, children); err != nil {
		return err
	}
	m := b.Manager
	lease, err := m.lock(ctx, parent, unix.LOCK_EX)
	if err != nil {
		return err
	}
	defer lease.Close()
	src, err := m.load(parent)
	if err != nil {
		return err
	}
	if src.Workload != nil && src.Workload.Spec.Mode != driver.ModeSession ||
		src.State != taskstate.Running && src.State != taskstate.Stopped {
		return errors.New("fork requires a running or stopped session")
	}
	if err := m.checkIdleProcesses(ctx, src); err != nil {
		return err
	}
	if b.PinFork != nil && src.Workload != nil && src.Workload.ImageRoot != "" {
		pin, err := b.PinFork(children)
		if err != nil {
			return err
		}
		defer pin.Close()
	}
	return filetree.PublishBranches(m.tasksDir, parent, children, func(child string) (bool, error) {
		t, err := m.load(child)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if t.ForkParent != parent {
			return false, fmt.Errorf("fork child %s already exists", child)
		}
		return true, nil
	}, func(stage string) error {
		if err := m.stageFork(ctx, stage, src, children); err != nil {
			for _, child := range children {
				err = errors.Join(err, removeTaskDirectory(filepath.Join(stage, child)))
			}
			return err
		}
		return nil
	})
}

func (m *Manager) stageFork(ctx context.Context, stage string, src Task, children []string) error {
	base := filepath.Join(stage, "fork-base.tar.gz")
	f, err := os.OpenFile(base, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = m.forkView(src).Export(ctx, f)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	source := m.dataPath(src.ID)
	private := src.Workload != nil && src.Workload.Spec.WritableRoot
	tree, work := "workspace", "workspace"
	if src.Workspace != nil {
		tree, work = "view", "view/workspace"
	}
	for _, id := range children {
		metadata := filepath.Join(stage, id)
		if err = os.Mkdir(metadata, 0700); err != nil {
			return err
		}
		to, err := createData(metadata, src.Workload)
		if err != nil {
			return err
		}
		if private {
			if err = filetree.ClonePrivate(source, to); err != nil {
				return err
			}
		} else {
			for _, name := range []string{tree, "home"} {
				if err = filetree.CloneTree(ctx, filepath.Join(source, name), filepath.Join(to, name)); err != nil {
					return err
				}
			}
			if src.Workspace != nil {
				if err = os.Symlink("view/workspace", filepath.Join(to, "workspace")); err != nil {
					return err
				}
			}
			if err = os.Mkdir(filepath.Join(to, "tmp"), 0700); err != nil {
				return err
			}
		}
		if runtime.GOOS == "darwin" || src.Workload != nil && src.Workload.Isolation == "landlock" {
			old, err := filepath.EvalSymlinks(filepath.Join(source, work))
			if err != nil {
				return err
			}
			tasks, err := filepath.EvalSymlinks(m.tasksDir)
			if err != nil {
				return err
			}
			target := filepath.Join(tasks, id)
			if to != metadata {
				target = filepath.Join(target, "data")
			}
			if err = relocateVenv(filepath.Join(to, work), old, filepath.Join(target, work)); err != nil {
				return err
			}
		}
		if err = os.WriteFile(filepath.Join(metadata, "lock"), nil, 0600); err != nil {
			return err
		}
		if err = os.Link(base, filepath.Join(metadata, "fork-base.tar.gz")); err != nil {
			return err
		}
		t := src
		t.ID, t.ForkParent, t.State = id, src.ID, taskstate.Running
		if src.Workload != nil {
			w := *src.Workload
			w.Spec.ID, w.Spec.ForkParent = id, src.ID
			t.Workload = &w
		}
		if err = save(metadata, t); err != nil {
			return err
		}
	}
	return nil
}

// On backends with physical workspace paths, virtualenv entry points encode the absolute interpreter path.
func relocateVenv(work, old, target string) error {
	dir := work
	for _, component := range []string{".venv", "bin"} {
		dir = filepath.Join(dir, component)
		if info, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
			return nil
		} else if err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		p := filepath.Join(dir, entry.Name())
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		if err = errors.Join(rewriteLauncher(f, p, old+"/.venv", target+"/.venv"), f.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (b *Backend) Merge(ctx context.Context, child string) (*workspace.Report, error) {
	m := b.Manager
	t, err := m.load(child)
	if err != nil {
		return nil, err
	}
	if t.ForkParent == "" {
		return nil, workspace.ErrNotFork
	}
	ids := []string{child, t.ForkParent}
	slices.Sort(ids)
	for _, id := range ids {
		lease, err := m.lock(ctx, id, unix.LOCK_EX)
		if err != nil {
			return nil, err
		}
		defer lease.Close()
	}
	if t, err = m.load(child); err != nil {
		return nil, err
	}
	parent, err := m.Running(t.ForkParent)
	if err != nil {
		return nil, err
	}
	if t.State != taskstate.Stopped && t.State != taskstate.Running {
		return nil, errors.New("merge requires a running or stopped child")
	}
	for _, task := range []Task{parent, t} {
		if err := m.checkIdleProcesses(ctx, task); err != nil {
			return nil, err
		}
	}
	base, err := os.Open(filepath.Join(m.path(child), "fork-base.tar.gz"))
	if err != nil {
		return nil, err
	}
	return workspace.MergeFork(ctx, base, m.forkView(t), m.forkView(parent))
}

// WithForkView is reserved for the controller's authenticated cross-node merge.
func (m *Manager) WithForkView(ctx context.Context, id string, use func(workspace.View, string)) error {
	f, err := m.lock(ctx, id, unix.LOCK_EX)
	if err != nil {
		return err
	}
	defer f.Close()
	t, err := m.Running(id)
	if err != nil {
		return err
	}
	if t.Workload == nil || t.Workload.Spec.Tenant == "" || t.Workload.Spec.Mode != driver.ModeSession {
		return errors.New("expected a managed session")
	}
	if err := m.checkIdleProcesses(ctx, t); err != nil {
		return err
	}
	base := ""
	if t.ForkParent != "" {
		base = filepath.Join(m.path(id), "fork-base.tar.gz")
	}
	use(m.forkView(t), base)
	return nil
}

func rewriteLauncher(f *os.File, name, old, target string) error {
	prefix, err := io.ReadAll(io.LimitReader(f, 8192))
	if err != nil || bytes.IndexByte(prefix, 0) >= 0 || !bytes.Contains(prefix, []byte(old)) {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() > 1<<20 {
		return fmt.Errorf("venv launcher %s exceeds 1 MiB", filepath.Base(name))
	}
	if _, err = f.Seek(0, 0); err != nil {
		return err
	}
	b, err := safefs.ReadLimited(f, 1<<20)
	if err != nil {
		return err
	}
	if int64(len(b))+int64(bytes.Count(b, []byte(old)))*int64(len(target)-len(old)) > 1<<20 {
		return errors.New("venv launcher exceeds 1 MiB")
	}
	tmp, err := os.CreateTemp(filepath.Dir(name), ".launcher-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(bytes.ReplaceAll(b, []byte(old), []byte(target)))
	if err == nil {
		err = tmp.Chmod(st.Mode().Perm())
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), name)
}
