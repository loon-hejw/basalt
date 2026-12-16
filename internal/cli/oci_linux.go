package cli

import (
	"errors"
	"github.com/hejw/likedocker/internal/ocispec"
	ctr "github.com/hejw/likedocker/internal/runtime"
	"github.com/spf13/cobra"
	"os"
)

func addOCI(root *cobra.Command) {
	root.AddCommand(&cobra.Command{Use: "oci OPERATION [options] ID", Short: "Manage an OCI runtime bundle", DisableFlagParsing: true, RunE: func(_ *cobra.Command, args []string) error { return foregroundExit(ocispec.Runtime(args)) }})
}

func configureClassic(root *cobra.Command, stateRoot string) {
	if os.Geteuid() == 0 {
		return
	}
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		switch cmd.Name() {
		case "run", "exec", "rm", "stop":
			if cmd.Parent().Name() == "volume" && cmd.Name() == "rm" {
				break
			}
			if cmd.Parent() != root {
				return nil
			}
		case "migrate", "rm-volume":
			return nil
		default:
			return nil
		}
		if cmd.Name() == "run" {
			if pol := cmd.Flags().Lookup("policy"); pol != nil && pol.Value.String() != "" {
				return nil
			}
			if netFlag := cmd.Flags().Lookup("network"); netFlag != nil {
				switch netFlag.Value.String() {
				case "egress":
					return nil
				case "host":
					return errors.New("rootless classic services cannot use --network host")
				}
			}
			if capFlag := cmd.Flags().Lookup("cap-add"); capFlag != nil && capFlag.Changed {
				return errors.New("rootless classic services cannot add Linux capabilities")
			}
		}
		if priv := cmd.Flags().Lookup("privileged"); priv != nil && priv.Value.String() == "true" {
			return errors.New("rootless classic services cannot be privileged")
		}
		return ctr.EnterRootless(stateRoot, cmd.Name(), args)
	}
}
