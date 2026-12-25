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
	RunWithInit(NewRootCommand)
}

func RunWithInit(buildRoot func(root string) *cobra.Command) {
	switch {
	case dispatchSandboxInit(os.Args[1:]):
	case ctr.IsInitProcess(os.Args):
		exitOnError(ctr.InitMain(), "init error: ")
	case isSupervisor(os.Args[1:]):
		exitOnError(runSupervisor(os.Args[1:]), "supervisor: ")
	default:
		root, err := defaultStateRoot()
		if err != nil {
			exitOnError(err, "error: ")
		}
		exitOnError(buildRoot(root).Execute(), "error: ")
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

func defaultStateRoot() (string, error) {
	root := storage.DefaultRoot
	if runtime.GOOS == "darwin" {
		root = ""
	} else if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		var err error
		if root, err = (local.Options{}).Root(); err != nil {
			return "", err
		}
	}
	return cmp.Or(os.Getenv("BASALT_ROOT"), root), nil
}

func NewRootCommand(root string) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:           "basalt",
		Short:         "Basalt Cloud-Native & AI Product Suite (Sandbox, CI, Cluster)",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	configurePlatform(rootCmd)
	addOCI(rootCmd)
	configureClassic(rootCmd, root)

	sandboxGroup := NewSandboxRootCommand(root)
	sandboxGroup.Use = "sandbox"
	sandboxGroup.Short = "AI Agent Sandbox Platform (up, init, create, exec, mcp, server, worker, router)"
	rootCmd.AddCommand(sandboxGroup)

	ciGroup := NewCIRootCommand(root)
	ciGroup.Use = "ci"
	ciGroup.Short = "Engineering CI/CD Runner (init, run, container, image, doctor)"
	rootCmd.AddCommand(ciGroup)

	return rootCmd
}

func Execute() error {
	root, err := defaultStateRoot()
	if err != nil {
		return err
	}
	return NewRootCommand(root).Execute()
}

func backendOptions(root string) local.Options {
	if root == storage.DefaultRoot {
		root = ""
	}
	return local.Options{StateRoot: root}
}
