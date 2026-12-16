package cli

import (
	"errors"
	"fmt"
	"os"

	"github.com/hejw/basalt/internal/runtime"
)

func Main() {
	if dispatchSandboxInit(os.Args[1:]) {
		return
	}
	if runtime.IsInitProcess(os.Args) {
		exitOnError(runtime.InitMain(), "init error: ")
		return
	}
	if isSupervisor(os.Args[1:]) {
		exitOnError(runSupervisor(os.Args[1:]), "supervisor: ")
		return
	}
	exitOnError(Execute(), "error: ")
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
