package cli

import (
	"fmt"
	"text/tabwriter"

	"github.com/hejw/basalt/internal/image"
	"github.com/spf13/cobra"
)

func addImagesCommands(rootCmd *cobra.Command, root string) {
	imagesCmd := &cobra.Command{
		Use:   "images",
		Short: "List local images",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := openImageStore(root)
			if err != nil {
				return err
			}
			imgs, err := store.ListImages()
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "REPOSITORY\tTAG\tREGISTRY\tPLATFORM\tLAYERS")
			for _, m := range imgs {
				identifier := m.Tag
				if m.Digest != "" {
					identifier = m.Digest
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\n", m.Name, identifier, m.Registry, m.Platform, len(m.Layers))
			}
			return w.Flush()
		},
	}

	rmiCmd := &cobra.Command{
		Use:   "rmi <name:tag>",
		Short: "Remove a local image",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := image.ParseReference(args[0])
			if err != nil {
				return err
			}
			store, err := openImageStore(root)
			if err != nil {
				return err
			}
			if err := store.RemoveReference(ref); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed %s\n", ref)
			return nil
		},
	}

	rootCmd.AddCommand(imagesCmd)
	rootCmd.AddCommand(rmiCmd)
}
