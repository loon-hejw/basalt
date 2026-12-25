package cli

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"

	"github.com/hejw/basalt/internal/auth"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/registry"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func openImageStore(root string) (*image.Store, error) {
	if root == storage.DefaultRoot && os.Geteuid() != 0 {
		var err error
		if root, err = (local.Options{}).Root(); err != nil {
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
	var input, output, platform, tag, pullPlatform, pullUser, pullPass, loginUser, loginPass string

	imageCmd := &cobra.Command{Use: "image", Short: "Manage images"}
	loadCmd := &cobra.Command{Use: "load [ARCHIVE]", Short: "Load a verified OCI image archive", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 {
			if input != "" {
				return errors.New("specify the input archive once")
			}
			input = args[0]
		}
		var reader io.Reader = cmd.InOrStdin()
		if input != "" && input != "-" {
			f, err := os.Open(input)
			if err != nil {
				return err
			}
			defer f.Close()
			reader = f
		}
		st, err := openImageStore(root)
		if err != nil {
			return err
		}
		rec, err := st.LoadArchive(cmd.Context(), reader, tag, platform)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Loaded %s:%s\n", rec.Name, rec.Tag)
		return err
	}}
	loadCmd.Flags().StringVarP(&input, "input", "i", "", "read the archive from this file")
	loadCmd.Flags().StringVar(&tag, "tag", "", "destination name and tag")
	loadCmd.Flags().StringVar(&platform, "platform", "", "select an OS/architecture from the archive")

	saveCmd := &cobra.Command{Use: "save IMAGE", Short: "Write an OCI image layout tar archive", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		st, err := openImageStore(root)
		if err != nil {
			return err
		}
		if output == "" || output == "-" {
			return st.SaveArchive(cmd.Context(), args[0], cmd.OutOrStdout())
		}
		f, err := os.CreateTemp(filepath.Dir(output), ".basalt-save-")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		if err = st.SaveArchive(cmd.Context(), args[0], f); err == nil {
			err = f.Sync()
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		return os.Rename(f.Name(), output)
	}}
	saveCmd.Flags().StringVarP(&output, "output", "o", "", "write the archive to this file")

	imageCmd.AddCommand(loadCmd, saveCmd,
		&cobra.Command{Use: "import <tar> <name:tag>", Short: "Import a rootfs tar (optionally gzipped) as an image", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := image.ParseReference(args[1])
			if err != nil {
				return err
			}
			if ref.Digest != "" {
				return errors.New("import requires a tag")
			}
			st, err := openImageStore(root)
			if err != nil {
				return err
			}
			if err := st.Import(args[0], ref.Repository, ref.Tag); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Imported %s:%s\n", ref.Repository, ref.Tag)
			return nil
		}},
		&cobra.Command{Use: "prune", Short: "Remove unused OCI layers, root filesystems and VM image caches", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := openImageStore(root)
			if err != nil {
				return err
			}
			removed, freed, err := st.PruneLayers()
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed %d image store entries (%.1f MB logical size)\n", len(removed), float64(freed)/(1024*1024))
			return nil
		}},
	)

	pullCmd := &cobra.Command{Use: "pull <name:tag>", Short: "Pull an image from a registry", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		reg, err := registry.Registry(args[0])
		if err != nil {
			return fmt.Errorf("parse ref: %w", err)
		}
		var override auth.Credentials
		if pullUser != "" && pullPass != "" {
			override = auth.Credentials{Username: pullUser, Password: pullPass}
		}
		st, err := openImageStore(root)
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Pulling %s ...\n", args[0])
		pulled, err := registry.Pull(st, args[0], pullPlatform, auth.Resolve(auth.DefaultPath(), reg, override, nil))
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Pulled %s (%d layers, %s)\n", image.Reference{Repository: pulled.Name, Tag: pulled.Tag, Digest: pulled.Digest}, len(pulled.Layers), pulled.Platform)
		return nil
	}}
	pullCmd.Flags().StringVar(&pullPlatform, "platform", "", "platform to pull (os/arch); empty uses host linux")
	pullCmd.Flags().StringVar(&pullUser, "username", "", "registry username (overrides stored credentials)")
	pullCmd.Flags().StringVar(&pullPass, "password", "", "registry password (overrides stored credentials)")

	loginCmd := &cobra.Command{Use: "login <registry>", Short: "Store credentials for a registry", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		user, pass, reader := loginUser, loginPass, bufio.NewReader(cmd.InOrStdin())
		if user == "" {
			fmt.Fprint(cmd.OutOrStdout(), "Username: ")
			line, err := reader.ReadString('\n')
			if err != nil {
				return fmt.Errorf("read username: %w", err)
			}
			user = strings.TrimSpace(line)
		}
		if pass == "" {
			fmt.Fprint(cmd.OutOrStdout(), "Password: ")
			var b []byte
			var err error
			if in, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(in.Fd())) {
				b, err = term.ReadPassword(int(in.Fd()))
			} else {
				var line string
				if line, err = reader.ReadString('\n'); err == io.EOF && line != "" {
					err = nil
				}
				b = []byte(strings.TrimRight(line, "\r\n"))
			}
			fmt.Fprintln(cmd.OutOrStdout())
			if err != nil {
				return fmt.Errorf("read password: %w", err)
			}
			pass = string(b)
		}
		if err := auth.Save(auth.DefaultPath(), args[0], auth.Credentials{Username: user, Password: pass}); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Saved credentials for %s\n", args[0])
		return nil
	}}
	loginCmd.Flags().StringVarP(&loginUser, "username", "u", "", "username (skips prompt)")
	loginCmd.Flags().StringVarP(&loginPass, "password", "p", "", "password (skips prompt)")

	rootCmd.AddCommand(imageCmd, pullCmd, loginCmd,
		&cobra.Command{Use: "images", Short: "List local images", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := openImageStore(root)
			if err != nil {
				return err
			}
			imgs, err := st.ListImages()
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "REPOSITORY\tTAG\tREGISTRY\tPLATFORM\tLAYERS")
			for _, m := range imgs {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\n", m.Name, cmp.Or(m.Digest, m.Tag), m.Registry, m.Platform, len(m.Layers))
			}
			return w.Flush()
		}},
		&cobra.Command{Use: "rmi <name:tag>", Short: "Remove a local image", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := image.ParseReference(args[0])
			if err != nil {
				return err
			}
			st, err := openImageStore(root)
			if err != nil {
				return err
			}
			if err := st.RemoveReference(ref); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed %s\n", ref)
			return nil
		}},
		&cobra.Command{Use: "logout <registry>", Short: "Remove stored credentials for a registry", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			if err := auth.Remove(auth.DefaultPath(), args[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed credentials for %s\n", args[0])
			return nil
		}},
	)
}
