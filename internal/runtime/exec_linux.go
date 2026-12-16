package runtime

import (
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/hejw/likedocker/internal/cgroups"
	"github.com/hejw/likedocker/internal/state"
	"golang.org/x/sys/unix"
)

// ExecInContainer runs a command inside a running container's namespaces by
// shelling out to nsenter against the container's PID. nsenter (from util-linux)
// joins the target's mount, UTS, IPC, network and PID namespaces and executes the command.
func ExecInContainer(st *state.Store, id string, args []string) error {
	return ExecWithIO(st, id, args, os.Stdin, os.Stdout, os.Stderr)
}

func ExecWithIO(st *state.Store, id string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return execWithIO(st, id, args, stdin, stdout, stderr, false)
}
func execWithIO(st *state.Store, id string, args []string, stdin io.Reader, stdout, stderr io.Writer, tty bool) error {
	c, err := st.Load(id)
	if err != nil {
		return err
	}
	if err := st.Reconcile(c); err != nil {
		return err
	}
	if c.Status != state.StatusRunning {
		return fmt.Errorf("container %q is not running (status %q)", id, c.Status)
	}
	if len(args) == 0 {
		return fmt.Errorf("exec requires a command")
	}

	if c.Restricted {
		exe, err := sealedForegroundHelper()
		if err != nil {
			return err
		}
		defer exe.Close()
		proc, err := payloadProc(c.PID)
		if err != nil {
			return err
		}
		defer proc.Close()
		group, err := cgroups.FromID(c.CgroupID).Open()
		if err != nil {
			return err
		}
		defer group.Close()
		cmd := foregroundCommandWithUserNS(proc, exe, !c.HostUserNS, append([]string{PayloadExec}, args...))
		cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
		imageEnv, _ := json.Marshal(c.ImageEnv)
		explicitEnv, _ := json.Marshal(c.Env)
		cmd.Env = append(cmd.Env, envImage+"="+string(imageEnv), envExplicit+"="+string(explicitEnv), envWorkdir+"="+c.WorkingDir)
		if len(c.Capabilities) > 0 {
			capData, _ := json.Marshal(c.Capabilities)
			cmd.Env = append(cmd.Env, envCapabilities+"="+string(capData))
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL, Credential: &syscall.Credential{Uid: 0, Gid: 0, Groups: []uint32{}}, UseCgroupFD: true, CgroupFD: int(group.Fd())}
		if rootlessService() {
			cmd.SysProcAttr.Credential.NoSetGroups = true
		}
		if tty {
			cmd.Env = append(cmd.Env, "LIKEDOCKER_EXEC_TTY=1")
		}
		return runForegroundExec(cmd)
	}
	// nsenter -t <pid> -m -u -i -n -p -- <cmd...>
	nsenterArgs := []string{
		"-t", strconv.Itoa(c.PID),
		"-m", "-u", "-i", "-n", "-p",
		"--",
	}
	nsenterArgs = append(nsenterArgs, args...)

	cmd := exec.Command("nsenter", nsenterArgs...)
	if tty {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	}
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func foregroundCommand(proc, exe *os.File, args []string) *exec.Cmd {
	return foregroundCommandWithUserNS(proc, exe, true, args)
}

func foregroundCommandWithUserNS(proc, exe *os.File, joinUserNS bool, args []string) *exec.Cmd {
	// nsenter opens these paths relative to the pinned proc directory, then
	// installs both the container root and cwd before it forks. The directory
	// fd itself is close-on-exec and never enters the container.
	flags := []string{"--preserve-credentials", "--setuid=0", "--setgid=0"}
	if joinUserNS {
		flags = append(flags, "--user=ns/user")
	}
	flags = append(flags,
		"--mount=ns/mnt", "--pid=ns/pid", "--ipc=ns/ipc", "--uts=ns/uts", "--net=ns/net",
		"--root=root", "--wd=root", "--", "/proc/self/fd/3",
	)
	cmd := exec.Command("nsenter", append(flags, args...)...)
	cmd.Dir = fmt.Sprintf("/proc/self/fd/%d", proc.Fd())
	cmd.ExtraFiles = []*os.File{exe}
	return cmd
}

func sealedForegroundHelper() (*os.File, error) {
	mode, err := os.ReadFile("/proc/sys/fs/suid_dumpable")
	if err != nil {
		return nil, err
	}
	exe, err := os.Open("/proc/self/exe")
	if err != nil {
		return nil, err
	}
	defer exe.Close()
	if err := checkForegroundHelper(exe, strings.TrimSpace(string(mode))); err != nil {
		return nil, err
	}
	const flags = unix.MFD_ALLOW_SEALING | unix.MFD_CLOEXEC
	fd, err := unix.MemfdCreate("likedocker-exec", flags|unix.MFD_EXEC)
	if errors.Is(err, unix.EINVAL) {
		// Kernels predating MFD_EXEC create executable memfds by default.
		fd, err = unix.MemfdCreate("likedocker-exec", flags)
	}
	if err != nil {
		return nil, fmt.Errorf("create executable memfd: %w", err)
	}
	f := os.NewFile(uintptr(fd), "likedocker-exec")
	defer f.Close()
	if _, err := io.Copy(f, exe); err != nil {
		return nil, err
	}
	if err := f.Chown(0, 0); err != nil {
		return nil, err
	}
	if err := f.Chmod(0711); err != nil {
		return nil, err
	}
	const seals = unix.F_SEAL_WRITE | unix.F_SEAL_SHRINK | unix.F_SEAL_GROW | unix.F_SEAL_SEAL
	if _, err := unix.FcntlInt(f.Fd(), unix.F_ADD_SEALS, seals); err != nil {
		return nil, fmt.Errorf("seal restricted exec helper: %w", err)
	}
	return os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", fd), unix.O_PATH, 0)
}

// The workload root must never supply a loader to the namespace setup helper.
func checkForegroundHelper(exe *os.File, dumpMode string) error {
	// For an execute-only image the kernel applies suid_dumpable at execve.
	if dumpMode != "0" && dumpMode != "2" {
		return errors.New("restricted exec requires fs.suid_dumpable to be 0 or 2")
	}
	const message = "restricted exec requires the static Linux build from make build-linux"
	if _, _, err := syscall.AllThreadsSyscall(syscall.SYS_GETPID, 0, 0, 0); err != 0 {
		return fmt.Errorf("%s: %w", message, err)
	}
	binary, err := elf.NewFile(exe)
	if err != nil {
		return err
	}
	for _, p := range binary.Progs {
		if p.Type == elf.PT_INTERP {
			return fmt.Errorf("%s: executable uses a dynamic loader", message)
		}
	}
	return nil
}

// The pipe belongs to this CLI. Signals queue during nsenter startup and EOF
// reaches the in-namespace waiter even if the CLI is killed without cleanup.
func runForegroundExec(cmd *exec.Cmd) error {
	reader, control, err := os.Pipe()
	if err != nil {
		return err
	}
	defer control.Close()
	cmd.ExtraFiles = append(cmd.ExtraFiles, reader)
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(signals)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := cmd.Start(); err != nil {
		reader.Close()
		return err
	}
	reader.Close()
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait() }()
	for {
		select {
		case sig := <-signals:
			_, _ = control.Write([]byte{byte(sig.(syscall.Signal))})
		case err := <-wait:
			return err
		}
	}
}
