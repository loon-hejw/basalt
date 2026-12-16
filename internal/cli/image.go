package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/image"
	"github.com/spf13/cobra"
)

func openImageStore(root string) (*image.Store, error) {
	if root == storage.DefaultRoot && os.Geteuid() != 0 {
		var err error
		root, err = (local.Options{}).Root()
		if err != nil {
			return nil, err
		}
	}
	if root == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return nil, err
		}
		root = filepath.Join(dir, "basalt")
	}
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		if err := storage.PrivateStateRoot(root); err != nil {
			return nil, err
		}
	}
	return image.NewStore(root), nil
}

func addImageCommands(rootCmd *cobra.Command, root string) {
	imageCmd := &cobra.Command{
		Use:   "image",
		Short: "Manage images",
	}

	imageImportCmd := &cobra.Command{
		Use:   "import <tar> <name:tag>",
		Short: "Import a rootfs tar (optionally gzipped) as an image",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			tarPath := args[0]
			ref, err := image.ParseReference(args[1])
			if err != nil {
				return err
			}
			if ref.Digest != "" {
				return fmt.Errorf("import requires a tag")
			}
			name, tag := ref.Repository, ref.Tag
			store, err := openImageStore(root)
			if err != nil {
				return err
			}
			if err := store.Import(tarPath, name, tag); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Imported %s:%s\n", name, tag)
			return nil
		},
	}

	imagePruneCmd := &cobra.Command{
		Use:   "prune",
		Short: "Remove unused OCI layers, root filesystems and VM image caches",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := openImageStore(root)
			if err != nil {
				return err
			}
			removed, freed, err := store.PruneLayers()
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed %d image store entries (%.1f MB logical size)\n", len(removed), float64(freed)/(1024*1024))
			return nil
		},
	}

	imageArchiveCommands(imageCmd, root)
	imageCmd.AddCommand(imageImportCmd)
	imageCmd.AddCommand(imagePruneCmd)
	rootCmd.AddCommand(imageCmd)
}
