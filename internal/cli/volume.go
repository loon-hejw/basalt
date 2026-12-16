package cli

import (
	"fmt"

	"github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/volume"
	"github.com/spf13/cobra"
)

func addVolumeCommands(rootCmd *cobra.Command, root string) {
	volumeCmd := &cobra.Command{
		Annotations: map[string]string{linuxOnly: "true"},
		Use:         "volume",
		Short:       "Manage volumes",
	}

	volumeCreateCmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a named volume",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := volume.NewStore(root).Create(args[0]); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), args[0])
			return nil
		},
	}

	volumeLsCmd := &cobra.Command{
		Use:   "ls",
		Short: "List volumes",
		RunE: func(cmd *cobra.Command, args []string) error {
			names, err := volume.NewStore(root).List()
			if err != nil {
				return err
			}
			for _, n := range names {
				fmt.Fprintln(cmd.OutOrStdout(), n)
			}
			return nil
		},
	}

	volumeRmCmd := &cobra.Command{
		Use:   "rm <name>",
		Short: "Remove a named volume and its data",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := runtime.RemoveVolume(cmd.Context(), root, args[0]); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), args[0])
			return nil
		},
	}

	var nobody bool
	migrate := &cobra.Command{Use: "migrate <name>", Short: "Migrate a stopped legacy volume to restricted subordinate ownership", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return runtime.MigrateVolume(cmd.Context(), root, args[0], nobody)
	}}
	migrate.Flags().BoolVar(&nobody, "legacy-nobody", false, "translate legacy host owner 65534 to container root")
	volumeCmd.AddCommand(migrate)
	volumeCmd.AddCommand(volumeCreateCmd)
	volumeCmd.AddCommand(volumeLsCmd)
	volumeCmd.AddCommand(volumeRmCmd)
	rootCmd.AddCommand(volumeCmd)
}
