package runtime

import (
	"fmt"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/state"
)

// StopContainer sends SIGTERM to the container's process and updates its state
// to stopped. If the process is already gone, it just reconciles the state.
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

	// Give it up to ~1s to exit, then escalate to SIGKILL if still alive.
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
