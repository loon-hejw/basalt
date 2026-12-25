package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container/isolation"
	"github.com/hejw/basalt/internal/driver/microvm"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/ocispec"
	ctr "github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/sandbox/session"
	"github.com/spf13/cobra"
)

func configurePlatform(*cobra.Command) {}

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
			if !(cmd.Parent().Name() == "volume" && cmd.Name() == "rm") && cmd.Parent() != root {
				return nil
			}
		default:
			return nil
		}
		if cmd.Name() == "run" {
			if f := cmd.Flags().Lookup("policy"); f != nil && f.Value.String() != "" {
				return nil
			}
			if f := cmd.Flags().Lookup("network"); f != nil {
				switch f.Value.String() {
				case "egress":
					return nil
				case "host":
					return errors.New("rootless classic services cannot use --network host")
				}
			}
			if f := cmd.Flags().Lookup("cap-add"); f != nil && f.Changed {
				return errors.New("rootless classic services cannot add Linux capabilities")
			}
		}
		if f := cmd.Flags().Lookup("privileged"); f != nil && f.Value.String() == "true" {
			return errors.New("rootless classic services cannot be privileged")
		}
		return ctr.EnterRootless(stateRoot, cmd.Name(), args)
	}
}

func operatorUID(name string) (int, error) {
	if name == driver.MicroVM && os.Geteuid() == 0 {
		return microvm.OperatorUID()
	}
	return os.Getuid(), nil
}

func isSupervisor(args []string) bool { return len(args) > 0 && args[0] == microvm.SupervisorCommand }

func runSupervisor(args []string) error {
	if (len(args) != 4 && len(args) != 5) || os.Geteuid() != 0 {
		return errors.New("invalid supervisor invocation")
	}
	b, err := microvm.OpenBackend(os.Getenv("BASALT_VM_CONFIG"), "", "")
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(args[3])
	if err != nil {
		return err
	}
	ready := os.NewFile(microvm.SupervisorReadyFD, "ready")
	if ready == nil {
		return errors.New("missing supervisor pipe")
	}
	return b.Config.Supervise(args[1], args[2], uid, ready, args[4:]...)
}

func dispatchSandboxInit(args []string) bool {
	if filepath.Base(os.Args[0]) == "basalt-oci" {
		exitOnError(foregroundExit(ocispec.Runtime(args)), "oci: ")
		return true
	}
	if len(args) == 0 {
		return false
	}
	if len(args) == 1 {
		for cmd, entry := range map[string]struct {
			fn     func() error
			prefix string
		}{
			ctr.ServiceProxyCommand:     {ctr.ServeServiceProxy, "service egress: "},
			isolation.CacheMountCommand: {isolation.CacheMountInit, "cache checkout: "},
			isolation.ProcessCommand:    {isolation.ProcessInit, "sandbox process: "},
			ctr.MappingHelper:           {ctr.HoldMapping, "volume mapping: "},
			isolation.LandlockCommand:   {isolation.LandlockInit, "Landlock init: "},
			isolation.Command:           {isolation.Init, "sandbox init: "},
		} {
			if args[0] == cmd {
				exitOnError(entry.fn(), entry.prefix)
				return true
			}
		}
	}
	switch {
	case len(args) == 4 && args[0] == session.ProcessCommand:
		exitOnError(session.RunProcessSupervisor(args[1], args[2], args[3]), "session processes: ")
	case args[0] == image.ProbeCommand:
		exitOnError(image.RunLayerProbe(args[1:]), "image layers: ")
	case len(args) > 1 && (args[0] == ctr.PayloadInit || args[0] == ctr.PayloadExec):
		exitOnError(foregroundExit(ctr.Payload(args[1:], args[0] == ctr.PayloadInit)), "isolated process: ")
	default:
		return false
	}
	return true
}
