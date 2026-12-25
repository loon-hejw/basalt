package isolation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/safefs"
	"golang.org/x/sys/unix"
)

// WithJobWorkspace publishes a fresh generation after a rootful job has exited.
func WithJobWorkspace(ctx context.Context, dir, taskDir string, run func(string) (completed bool, err error)) (err error) {
	if dir == "" || os.Geteuid() != 0 {
		_, err := run(dir)
		return err
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return err
	}
	parent, err := openPrivateJobDirectory(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer parent.Close()
	base := filepath.Base(dir)
	fd, err := unix.Openat(int(parent.Fd()), base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open job workspace: %w", err)
	}
	source := os.NewFile(uintptr(fd), dir)
	defer source.Close()
	original, err := source.Stat()
	if err != nil {
		return err
	}
	if original.Sys().(*syscall.Stat_t).Uid != 0 {
		return errors.New("rootful job workspace must be owned by root")
	}
	if err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("lock job workspace: %w", err)
	}
	task, err := openPrivateJobDirectory(taskDir)
	if err != nil {
		return err
	}
	defer task.Close()
	taskPath, sourcePath, parentPath := fmt.Sprintf("/proc/self/fd/%d", task.Fd()), fmt.Sprintf("/proc/self/fd/%d", fd), fmt.Sprintf("/proc/self/fd/%d", parent.Fd())
	if taskDir, err = os.Readlink(taskPath); err != nil {
		return err
	}
	canonical, err := os.Readlink(sourcePath)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(canonical, taskDir); err != nil {
		return err
	} else if rel != ".." && !strings.HasPrefix(rel, "../") {
		return errors.New("job workspace contains the task directory")
	}
	if err = checkWorkspaceMounts(canonical); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parentPath, ".job-publish-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, filetree.RemoveTree(stage)) }()
	a, b := filepath.Join(stage, "probe-a"), filepath.Join(stage, "probe-b")
	if err = errors.Join(os.Mkdir(a, 0700), os.Mkdir(b, 0700)); err != nil {
		return err
	}
	if err = filetree.ExchangeDirs(a, b); err != nil {
		return fmt.Errorf("job workspace requires directory exchange: %w", err)
	}
	scratch, err := os.MkdirTemp(taskPath, ".job-work-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, filetree.RemoveTree(scratch)) }()
	work, publish := filepath.Join(scratch, "workspace"), filepath.Join(stage, "publish")
	if err = filetree.CloneTree(ctx, sourcePath+"/.", work); err != nil {
		return err
	}
	physicalWork := filepath.Join(taskDir, filepath.Base(scratch), "workspace")
	childSource, err := safefs.OpenPhysicalDirectory(physicalWork)
	if err != nil {
		return err
	}
	defer childSource.Close()
	candidate, e1 := childSource.Stat()
	expected, e2 := os.Stat(work)
	if err = errors.Join(e1, e2); err != nil {
		return err
	}
	if !os.SameFile(expected, candidate) {
		return errors.New("job scratch directory changed before execution")
	}
	complete, err := run(physicalWork)
	if err != nil || !complete {
		return err
	}
	if err = filetree.CloneTree(ctx, work, publish); err != nil {
		return err
	}
	dest := filepath.Join(parentPath, base)
	if current, err := os.Lstat(dest); err != nil {
		return err
	} else if !os.SameFile(original, current) {
		return errors.New("job workspace changed during execution")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if canonical, err = os.Readlink(sourcePath); err != nil {
		return err
	}
	if err = checkWorkspaceMounts(canonical); err != nil {
		return err
	}
	return filetree.ExchangeDirs(publish, dest)
}

func openPrivateJobDirectory(path string) (*os.File, error) {
	dir, err := safefs.OpenPhysicalDirectory(path)
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat()
	if err != nil {
		dir.Close()
		return nil, err
	}
	if info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0077 != 0 {
		dir.Close()
		return nil, fmt.Errorf("rootful job workspace requires a private root-owned directory: %s", path)
	}
	return dir, nil
}

func checkWorkspaceMounts(dir string) error {
	return safefs.ScanMountInfo("/proc/self/mountinfo", func(fields []string) error {
		if mount := safefs.UnescapeMountInfo(fields[4]); mount == dir || strings.HasPrefix(mount, dir+"/") {
			return fmt.Errorf("cannot exchange job workspace containing mount %s", mount)
		}
		return nil
	})
}
