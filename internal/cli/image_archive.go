package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
)

func imageArchiveCommands(parent *cobra.Command, root string) {
	var input, output, platform, tag string
	load := &cobra.Command{Use: "load [ARCHIVE]", Short: "Load a verified OCI image archive", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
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
		record, err := st.LoadArchive(cmd.Context(), reader, tag, platform)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Loaded %s:%s\n", record.Name, record.Tag)
		return err
	}}
	load.Flags().StringVarP(&input, "input", "i", "", "read the archive from this file")
	load.Flags().StringVar(&tag, "tag", "", "destination name and tag")
	load.Flags().StringVar(&platform, "platform", "", "select an OS/architecture from the archive")
	save := &cobra.Command{Use: "save IMAGE", Short: "Write an OCI image layout tar archive", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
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
		err = st.SaveArchive(cmd.Context(), args[0], f)
		if err == nil {
			err = f.Sync()
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		return os.Rename(f.Name(), output)
	}}
	save.Flags().StringVarP(&output, "output", "o", "", "write the archive to this file")
	parent.AddCommand(load, save)
}
