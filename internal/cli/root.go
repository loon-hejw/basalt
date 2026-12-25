package cli

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"runtime"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/driver/local"
	ctr "github.com/hejw/basalt/internal/runtime"
	"github.com/spf13/cobra"
)

const linuxOnly = "linux_only"

func Main() {
	switch {
	case dispatchSandboxInit(os.Args[1:]):
	case ctr.IsInitProcess(os.Args):
		exitOnError(ctr.InitMain(), "init error: ")
	case isSupervisor(os.Args[1:]):
		exitOnError(runSupervisor(os.Args[1:]), "supervisor: ")
	default:
		exitOnError(Execute(), "error: ")
	}
}

func exitOnError(err error, prefix string) {
	if err == nil {
		return
	}
	var status exitStatus
	if errors.As(err, &status) {
		os.Exit(int(status))
	}
	fmt.Fprintln(os.Stderr, prefix+err.Error())
	os.Exit(1)
}

func NewRootCommand(root string) *cobra.Command {
	rootCmd := &cobra.Command{Use: "basalt", Short: "Manage containers, sandbox sessions and CI pipelines", SilenceUsage: true, SilenceErrors: true}
	configurePlatform(rootCmd)
	addOCI(rootCmd)
	configureClassic(rootCmd, root)
	addContainerCommands(rootCmd, root)
	addImageCommands(rootCmd, root)
	addPipelineCommands(rootCmd, root)
	addSandboxCommands(rootCmd, root)
	return rootCmd
}

func Execute() error {
	root := storage.DefaultRoot
	if runtime.GOOS == "darwin" {
		root = ""
	} else if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		var err error
		if root, err = (local.Options{}).Root(); err != nil {
			return err
		}
	}
	root = cmp.Or(os.Getenv("BASALT_ROOT"), root)
	return NewRootCommand(root).Execute()
}

func backendOptions(root string) local.Options {
	if root == storage.DefaultRoot {
		root = ""
	}
	return local.Options{StateRoot: root}
}
