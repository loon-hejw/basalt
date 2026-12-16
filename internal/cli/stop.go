package cli

import (
	"fmt"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/spf13/cobra"
)

func addStopCommands(rootCmd *cobra.Command, root string) {
	stopCmd := &cobra.Command{
		Annotations: map[string]string{linuxOnly: "true"},
		Use:         "stop <id>",
		Short:       "Stop a running container (SIGTERM, then SIGKILL)",
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			backend, err := local.Open(driver.Container, backendOptions(root))
			if err != nil {
				return err
			}
			if err := backend.Stop(cmd.Context(), args[0]); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), args[0])
			return nil
		},
	}

	rootCmd.AddCommand(stopCmd)
}
