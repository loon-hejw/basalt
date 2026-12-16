package cli

import (
	"errors"
	"os/exec"
	"syscall"

	"github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/state"
	"github.com/spf13/cobra"
)

func foregroundExit(err error) error {
	var ex *exec.ExitError
	if errors.As(err, &ex) {
		if status, ok := ex.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return exitStatus(128 + status.Signal())
		}
		return exitStatus(ex.ExitCode())
	}
	return err
}

func addExecCommands(rootCmd *cobra.Command, root string) {
	var interactive, tty bool
	execCmd := &cobra.Command{
		Annotations: map[string]string{linuxOnly: "true"},
		Use:         "exec <id> -- COMMAND [ARG...]",
		Short:       "Run a command inside a running container",
		Args:        cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			st := state.NewStore(root)
			id := args[0]
			if tty {
				return foregroundExit(runtime.ExecTerminal(st, id, args[1:], interactive, cmd.InOrStdin(), cmd.OutOrStdout()))
			}
			return foregroundExit(runtime.ExecWithIO(st, id, args[1:], cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()))
		},
	}

	execCmd.Flags().BoolVarP(&interactive, "interactive", "i", false, "Keep standard input open")
	execCmd.Flags().BoolVarP(&tty, "tty", "t", false, "Allocate a controlling terminal")
	rootCmd.AddCommand(execCmd)
}
