//go:build !linux

package runtime

import (
	"context"
	"io"
	"os/exec"

	"github.com/hejw/likedocker/internal/state"
)

func setInitNamespaces(cmd *exec.Cmd, _ bool) {
	cmd.Err = ErrRequiresLinux
}

func InitMain() error { return ErrRequiresLinux }

func Run(ContainerSpec) (string, error) { return "", ErrRequiresLinux }

func ExecInContainer(*state.Store, string, []string) error { return ErrRequiresLinux }

func StopContainer(*state.Store, string) error { return ErrRequiresLinux }

func RemoveContainer(*state.Store, string, bool) error { return ErrRequiresLinux }

func RunAt(*state.Store, ContainerSpec) (string, error) { return "", ErrRequiresLinux }

func ExecWithIO(*state.Store, string, []string, io.Reader, io.Writer, io.Writer) error {
	return ErrRequiresLinux
}

func RemoveVolume(context.Context, string, string) error { return ErrRequiresLinux }

func MigrateVolume(context.Context, string, string, bool) error { return ErrRequiresLinux }

func ExecTerminal(*state.Store, string, []string, bool, io.Reader, io.Writer) error {
	return ErrRequiresLinux
}
