package cli

import (
	"github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/state"
	"github.com/spf13/cobra"
)

func addLogsCommands(rootCmd *cobra.Command, root string) {
	logsCmd := &cobra.Command{
		Annotations: map[string]string{linuxOnly: "true"},
		Use:         "logs <id>",
		Short:       "Show a container's output (background containers only)",
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Validate the container exists before reading logs.
			st := state.NewStore(root)
			if _, err := st.Load(args[0]); err != nil {
				return err
			}
			data, err := runtime.ReadLogs(st.Root, args[0])
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(data)
			return err
		},
	}

	rootCmd.AddCommand(logsCmd)
}
