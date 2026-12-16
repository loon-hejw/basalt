package cli

import (
	"encoding/json"
	"fmt"

	"github.com/hejw/basalt/internal/driver/container"
	"github.com/hejw/basalt/internal/state"
	"github.com/spf13/cobra"
)

func addInspectCommands(rootCmd *cobra.Command, root string) {
	inspectCmd := &cobra.Command{
		Annotations: map[string]string{linuxOnly: "true"},
		Use:         "inspect <id>",
		Short:       "Show a container's metadata as JSON",
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			backend := container.Backend{Store: state.NewStore(root)}
			c, err := backend.InspectService(args[0])
			if err != nil {
				return err
			}
			data, err := json.MarshalIndent(c, "", "  ")
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(data))
			return nil
		},
	}

	rootCmd.AddCommand(inspectCmd)
}
