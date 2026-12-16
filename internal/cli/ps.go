package cli

import (
	"fmt"
	"text/tabwriter"

	"github.com/hejw/basalt/internal/driver/container"
	"github.com/hejw/basalt/internal/state"
	"github.com/spf13/cobra"
)

func addPsCommands(rootCmd *cobra.Command, root string) {
	var psAll bool

	psCmd := &cobra.Command{
		Annotations: map[string]string{linuxOnly: "true"},
		Use:         "ps",
		Short:       "List containers",
		RunE: func(cmd *cobra.Command, args []string) error {
			backend := container.Backend{Store: state.NewStore(root)}
			list, err := backend.ListServices()
			if err != nil {
				return err
			}

			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 3, ' ', 0)
			fmt.Fprintln(w, "CONTAINER ID\tNAME\tIMAGE\tSTATUS\tPID")
			for _, c := range list {
				if !psAll && c.Status != state.StatusRunning {
					continue
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\n", c.ID, c.Name, c.Image, c.Status, c.PID)
			}
			return w.Flush()
		},
	}

	psCmd.Flags().BoolVarP(&psAll, "all", "a", false, "show all containers (default shows just running)")
	rootCmd.AddCommand(psCmd)
}
