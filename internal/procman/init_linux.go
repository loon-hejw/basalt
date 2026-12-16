package procman

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"strconv"

	"golang.org/x/sys/unix"
)

func InitReadyFile() (*os.File, error) {
	fd, err := strconv.Atoi(os.Getenv("BASALT_PROCESS_READY_FD"))
	if err != nil || fd < 3 {
		return nil, errors.New("missing process readiness descriptor")
	}
	unix.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), "process ready"), nil
}

// InitReadyFile opens the inherited pipe used to acknowledge a successful exec.
// RunAsInit starts the command in the foreground process group. PID 1 reaps
// children and preserves the command's exit status for the manager.
func RunAsInit(program string, args, env []string, ready *os.File) error {
	if os.Getpid() != 1 {
		return errors.New("process init requires a private PID namespace")
	}
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, unix.SIGTERM, unix.SIGHUP, unix.SIGINT)
	defer signal.Stop(signals)
	cmd := &exec.Cmd{Path: program, Args: args, Env: env, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer cmd.Process.Release()
	if _, err := ready.Write([]byte{1}); err != nil {
		return err
	}
	ready.Close()
	for {
		var status unix.WaitStatus
		pid, err := unix.Wait4(-1, &status, 0, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if pid != cmd.Process.Pid {
			continue
		}
		if status.Signaled() {
			os.Exit(128 + int(status.Signal()))
		}
		os.Exit(status.ExitStatus())
	}
}
