package process

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// WaitExited waits for a child to exit and keeps its PID reserved until Wait.
func WaitExited(pid int) error {
	for {
		if err := unix.Waitid(unix.P_PID, pid, nil, unix.WEXITED|unix.WNOWAIT, nil); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func killProcessGroup(pid int) error { return unix.Kill(-pid, unix.SIGKILL) }

func BundledCommand(ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	if dir == "" {
		return exec.CommandContext(ctx, name, args...)
	}
	flags := []string{"--inhibit-cache", "--library-path", filepath.Join(dir, "lib"), filepath.Join(dir, name)}
	return exec.CommandContext(ctx, filepath.Join(dir, "ld.so"), append(flags, args...)...)
}
