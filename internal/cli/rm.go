package cli

import (
	"fmt"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/spf13/cobra"
)

func addRmCommands(rootCmd *cobra.Command, root string) {
	var rmForce bool

	rmCmd := &cobra.Command{
		Annotations: map[string]string{linuxOnly: "true"},
		Use:         "rm <id>",
		Short:       "Remove a container (unmounts rootfs, deletes cgroup and metadata)",
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			backend, err := local.Open(driver.Container, backendOptions(root))
			if err != nil {
				return err
			}
			if err := backend.Remove(cmd.Context(), args[0], rmForce); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), args[0])
			return nil
		},
	}

	rmCmd.Flags().BoolVarP(&rmForce, "force", "f", false, "force removal of a running container (SIGKILL)")
	rootCmd.AddCommand(rmCmd)
}
