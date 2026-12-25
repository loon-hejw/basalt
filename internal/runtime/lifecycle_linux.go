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

func StopContainer(st *state.Store, id string) error {
	c, err := st.Load(id)
	if err != nil {
		return err
	}
	if c.Status != state.StatusRunning {
		return st.Reconcile(c)
	}
	if err := syscall.Kill(c.PID, syscall.SIGTERM); err != nil {
		if err == syscall.ESRCH {
			c.Status = state.StatusExited
			return st.Save(c)
		}
		return fmt.Errorf("send SIGTERM to pid %d: %w", c.PID, err)
	}
	if !waitForExit(c.PID, time.Second) {
		if err := syscall.Kill(c.PID, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
			return err
		}
		if !waitForExit(c.PID, time.Second) {
			return fmt.Errorf("container %q still has a live process", id)
		}
	}
	c.Status = state.StatusStopped
	return st.Save(c)
}

func RemoveContainer(st *state.Store, id string, force bool) error {
	c, err := st.Load(id)
	if err != nil {
		return err
	}
	if err := st.Reconcile(c); err != nil {
		return err
	}
	if c.Status == state.StatusRunning {
		if !force {
			return fmt.Errorf("container %q is running; stop it first or use --force", id)
		}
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
	mount := c.Rootfs
	if mount == "" {
		mount = filepath.Join(storage.ContainerDir(st.Root, c.ID), "merged")
	}
	if err := syscall.Unmount(mount, syscall.MNT_DETACH); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOENT) {
		return err
	}
	if c.CgroupID != "" {
		if err := cgroups.FromID(c.CgroupID).Delete(); err != nil {
			return err
		}
	}
	return network.Teardown(st.Root, c.ID, c.HostVeth, c.IP, c.Ports)
}

func waitForExit(pid int, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			return true
		}
	}
	return false
}
