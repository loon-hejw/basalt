package cli

import (
	"fmt"

	"github.com/hejw/basalt/internal/auth"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/registry"
	"github.com/spf13/cobra"
)

func addPullCommands(rootCmd *cobra.Command, root string) {
	var (
		pullPlatform string
		pullUsername string
		pullPassword string
	)

	pullCmd := &cobra.Command{
		Use:   "pull <name:tag>",
		Short: "Pull an image from a registry",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := args[0]
			reg, err := registry.Registry(ref)
			if err != nil {
				return fmt.Errorf("parse ref: %w", err)
			}

			var override auth.Credentials
			if pullUsername != "" && pullPassword != "" {
				override = auth.Credentials{Username: pullUsername, Password: pullPassword}
			}
			creds := auth.Resolve(auth.DefaultPath(), reg, override, nil)

			store, err := openImageStore(root)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Pulling %s ...\n", ref)
			pulled, err := registry.Pull(store, ref, pullPlatform, creds)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Pulled %s (%d layers, %s)\n",
				image.Reference{Repository: pulled.Name, Tag: pulled.Tag, Digest: pulled.Digest}, len(pulled.Layers), pulled.Platform)
			return nil
		},
	}

	pullCmd.Flags().StringVar(&pullPlatform, "platform", "", "platform to pull (os/arch); empty uses host linux")
	pullCmd.Flags().StringVar(&pullUsername, "username", "", "registry username (overrides stored credentials)")
	pullCmd.Flags().StringVar(&pullPassword, "password", "", "registry password (overrides stored credentials)")
	rootCmd.AddCommand(pullCmd)
}
