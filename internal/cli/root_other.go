//go:build !linux

package cli

import (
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
