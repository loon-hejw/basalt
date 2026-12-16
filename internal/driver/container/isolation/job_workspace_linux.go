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
// The callback reports whether the command completed. Only completed commands publish.
func WithJobWorkspace(ctx context.Context, dir, taskDir string, run func(string) (completed bool, err error)) (err error) {
	if dir == "" || os.Geteuid() != 0 {
		_, err := run(dir)
		return err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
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
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("lock job workspace: %w", err)
	}

	task, err := openPrivateJobDirectory(taskDir)
	if err != nil {
		return err
	}
	defer task.Close()
	taskPath := fmt.Sprintf("/proc/self/fd/%d", task.Fd())
	taskDir, err = os.Readlink(taskPath)
	if err != nil {
		return err
	}
	sourcePath := fmt.Sprintf("/proc/self/fd/%d", fd)
	canonical, err := os.Readlink(sourcePath)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(canonical, taskDir)
	if err != nil {
		return err
	}
	if rel != ".." && !strings.HasPrefix(rel, "../") {
		return errors.New("job workspace contains the task directory")
	}
	if err := checkWorkspaceMounts(canonical); err != nil {
		return err
	}
	parentPath := fmt.Sprintf("/proc/self/fd/%d", parent.Fd())
	stage, err := os.MkdirTemp(parentPath, ".job-publish-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, filetree.RemoveTree(stage)) }()
	// Probe the publication filesystem before the command can have side effects.
	a, b := filepath.Join(stage, "probe-a"), filepath.Join(stage, "probe-b")
	if err := os.Mkdir(a, 0700); err != nil {
		return err
	}
	if err := os.Mkdir(b, 0700); err != nil {
		return err
	}
	if err := filetree.ExchangeDirs(a, b); err != nil {
		return fmt.Errorf("job workspace requires directory exchange: %w", err)
	}

	// Bind only a manager-owned path. Renaming an ancestor of the caller's
	// directory can never redirect the job's writable mount.
	scratch, err := os.MkdirTemp(taskPath, ".job-work-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, filetree.RemoveTree(scratch)) }()
	work, publish := filepath.Join(scratch, "workspace"), filepath.Join(stage, "publish")
	if err = filetree.CloneTree(ctx, sourcePath+"/.", work); err != nil {
		return err
	}
	// The child opens its bind source in another mount namespace. Give it a
	// physical path, and keep using the pinned task directory for host I/O.
	physicalWork := filepath.Join(taskDir, filepath.Base(scratch), "workspace")
	childSource, err := safefs.OpenPhysicalDirectory(physicalWork)
	if err != nil {
		return err
	}
	defer childSource.Close()
	candidate, err := childSource.Stat()
	if err != nil {
		return err
	}
	expected, err := os.Stat(work)
	if err != nil {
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
	current, err := os.Lstat(dest)
	if err != nil {
		return err
	}
	if !os.SameFile(original, current) {
		return errors.New("job workspace changed during execution")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// The old generation will be removed after the exchange. Never retire a
	// tree containing a live mount, including a nested bind on the same device.
	canonical, err = os.Readlink(sourcePath)
	if err != nil {
		return err
	}
	if err := checkWorkspaceMounts(canonical); err != nil {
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
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mount := unescape.Replace(fields[4])
		if mount == dir || strings.HasPrefix(mount, dir+"/") {
			return fmt.Errorf("cannot exchange job workspace containing mount %s", mount)
		}
	}
	return nil
}
