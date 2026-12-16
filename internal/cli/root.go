package cli

import (
	"os"
	"runtime"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/spf13/cobra"
)

const linuxOnly = "linux_only"

func NewRootCommand(root string) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:           "basalt",
		Short:         "Manage containers, sandbox sessions and CI pipelines",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	configurePlatform(rootCmd)
	addOCI(rootCmd)
	configureClassic(rootCmd, root)
	addExecCommands(rootCmd, root)
	addImageCommands(rootCmd, root)
	addImagesCommands(rootCmd, root)
	addInspectCommands(rootCmd, root)
	addLoginCommands(rootCmd, root)
	addLogsCommands(rootCmd, root)
	addPipelineCommands(rootCmd, root)
	addPsCommands(rootCmd, root)
	addPullCommands(rootCmd, root)
	addRmCommands(rootCmd, root)
	addRunCommands(rootCmd, root)
	addStopCommands(rootCmd, root)
	addVolumeCommands(rootCmd, root)
	addSandboxCommands(rootCmd, root)
	return rootCmd
}

// Execute runs the root command. Called from main on the normal CLI path.
func Execute() error {
	root := storage.DefaultRoot
	if runtime.GOOS == "darwin" {
		// Only image commands need the user's Application Support directory.
		root = ""
	}
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		var err error
		root, err = (local.Options{}).Root()
		if err != nil {
			return err
		}
	}
	if custom := os.Getenv("BASALT_ROOT"); custom != "" {
		root = custom
	}
	return NewRootCommand(root).Execute()
}

func backendOptions(root string) local.Options {
	if root == storage.DefaultRoot {
		root = ""
	}
	return local.Options{StateRoot: root}
}
