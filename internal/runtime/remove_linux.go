package runtime

import (
	"errors"
	"fmt"
	"path/filepath"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/cgroups"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/network"
	"github.com/hejw/basalt/internal/state"
)

// RemoveContainer tears down a container: refuses if still running (unless
// force), unmounts its overlay rootfs, deletes its cgroup, and removes its
// on-disk directory and metadata.
func RemoveContainer(st *state.Store, id string, force bool) error {
	c, err := st.Load(id)
	if err != nil {
		return err
	}

	if err := st.Reconcile(c); err != nil {
		return err
	}
	if c.Status == state.StatusRunning && !force {
		return fmt.Errorf("container %q is running; stop it first or use --force", id)
	}
	if c.Status == state.StatusRunning && force {
		if err := syscall.Kill(c.PID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		if !waitForExit(c.PID, time.Second) {
			return fmt.Errorf("container %q still has a live process", id)
		}
	}

	if err := releaseContainerResources(st, c); err != nil {
		return err
	}
	return st.Remove(id)
}

func releaseContainerResources(st *state.Store, c *state.Container) error {
	id := c.ID
	mount := c.Rootfs
	if mount == "" {
		mount = filepath.Join(storage.ContainerDir(st.Root, id), "merged")
	}
	err := syscall.Unmount(mount, syscall.MNT_DETACH)
	if err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOENT) {
		return err
	}
	if c.CgroupID != "" {
		if err := cgroups.FromID(c.CgroupID).Delete(); err != nil {
			return err
		}
	}
	if err := network.Teardown(st.Root, id, c.HostVeth, c.IP, c.Ports); err != nil {
		return err
	}
	return nil
}

// waitForExit polls until the process with the given pid is gone or the
// timeout elapses. It is used after SIGKILL so that the cgroup can be deleted
// once its last member process has been reaped.
func waitForExit(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, syscall.Signal(0)); err == syscall.ESRCH {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}
