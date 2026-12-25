//go:build !linux

package cli

import (
	"errors"
	"os"

	"github.com/hejw/basalt/internal/runtime"
	"github.com/spf13/cobra"
)

func configurePlatform(rootCmd *cobra.Command) {
	rootCmd.PersistentPreRunE = func(command *cobra.Command, _ []string) error {
		for c := command; c != nil; c = c.Parent() {
			if c.Annotations[linuxOnly] == "true" {
				return runtime.ErrRequiresLinux
			}
		}
		return nil
	}
}

func addOCI(*cobra.Command)                     {}
func configureClassic(*cobra.Command, string)   {}
func operatorUID(string) (int, error)           { return os.Getuid(), nil }
func isSupervisor([]string) bool                { return false }
func runSupervisor([]string) error              { return errors.New("supervisor requires Linux") }
func dispatchSandboxInit([]string) bool         { return false }
