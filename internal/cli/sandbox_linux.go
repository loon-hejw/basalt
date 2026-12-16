package cli

import (
	"errors"
	"github.com/hejw/basalt/internal/ocispec"
	"os"
	"path/filepath"
	"strconv"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container/isolation"
	"github.com/hejw/basalt/internal/driver/microvm"
	"github.com/hejw/basalt/internal/image"
	ctr "github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/sandbox/session"
)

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
	if len(args) == 1 && args[0] == ctr.ServiceProxyCommand {
		exitOnError(ctr.ServeServiceProxy(), "service egress: ")
		return true
	}
	if len(args) == 4 && args[0] == session.ProcessCommand {
		exitOnError(session.RunProcessSupervisor(args[1], args[2], args[3]), "session processes: ")
		return true
	}
	if len(args) == 1 && args[0] == isolation.CacheMountCommand {
		exitOnError(isolation.CacheMountInit(), "cache checkout: ")
		return true
	}
	if len(args) == 1 && args[0] == isolation.ProcessCommand {
		exitOnError(isolation.ProcessInit(), "sandbox process: ")
		return true
	}
	if len(args) > 0 && args[0] == image.ProbeCommand {
		exitOnError(image.RunLayerProbe(args[1:]), "image layers: ")
		return true
	}
	if len(args) == 1 && args[0] == ctr.MappingHelper {
		exitOnError(ctr.HoldMapping(), "volume mapping: ")
		return true
	}
	if len(args) > 1 && (args[0] == ctr.PayloadInit || args[0] == ctr.PayloadExec) {
		exitOnError(foregroundExit(ctr.Payload(args[1:], args[0] == ctr.PayloadInit)), "isolated process: ")
		return true
	}
	if len(args) == 1 && args[0] == isolation.LandlockCommand {
		exitOnError(isolation.LandlockInit(), "Landlock init: ")
		return true
	}
	if len(args) != 1 || args[0] != isolation.Command {
		return false
	}
	exitOnError(isolation.Init(), "sandbox init: ")
	return true
}
