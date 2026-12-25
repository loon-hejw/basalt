package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/hejw/basalt/internal/cgroups"
	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/state"
	"golang.org/x/sys/unix"
)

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
		imageEnv, _ := json.Marshal(c.ImageEnv)
		explicitEnv, _ := json.Marshal(c.Env)
		cmd.Env = []string{
			"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
			envImage + "=" + string(imageEnv), envExplicit + "=" + string(explicitEnv), envWorkdir + "=" + c.WorkingDir,
		}
		if len(c.Capabilities) > 0 {
			capData, _ := json.Marshal(c.Capabilities)
			cmd.Env = append(cmd.Env, envCapabilities+"="+string(capData))
		}
		if tty {
			cmd.Env = append(cmd.Env, "BASALT_EXEC_TTY=1")
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Setsid: true, Pdeathsig: syscall.SIGKILL,
			Credential:  &syscall.Credential{Uid: 0, Gid: 0, Groups: []uint32{}, NoSetGroups: rootlessService()},
			UseCgroupFD: true, CgroupFD: int(group.Fd()),
		}
		return runForegroundExec(cmd)
	}
	cmd := exec.Command("nsenter", append([]string{"-t", strconv.Itoa(c.PID), "-m", "-u", "-i", "-n", "-p", "--"}, args...)...)
	if tty {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	return cmd.Run()
}

func foregroundCommand(proc, exe *os.File, args []string) *exec.Cmd {
	return foregroundCommandWithUserNS(proc, exe, true, args)
}

func foregroundCommandWithUserNS(proc, exe *os.File, joinUserNS bool, args []string) *exec.Cmd {
	flags := []string{"--preserve-credentials", "--setuid=0", "--setgid=0"}
	if joinUserNS {
		flags = append(flags, "--user=ns/user")
	}
	flags = append(flags, "--mount=ns/mnt", "--pid=ns/pid", "--ipc=ns/ipc", "--uts=ns/uts", "--net=ns/net", "--root=root", "--wd=root", "--", "/proc/self/fd/3")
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
	fd, err := unix.MemfdCreate("basalt-exec", flags|unix.MFD_EXEC)
	if errors.Is(err, unix.EINVAL) {
		fd, err = unix.MemfdCreate("basalt-exec", flags)
	}
	if err != nil {
		return nil, fmt.Errorf("create executable memfd: %w", err)
	}
	f := os.NewFile(uintptr(fd), "basalt-exec")
	defer f.Close()
	if _, err := io.Copy(f, exe); err != nil {
		return nil, err
	}
	if err := errors.Join(f.Chown(0, 0), f.Chmod(0711)); err != nil {
		return nil, err
	}
	const seals = unix.F_SEAL_WRITE | unix.F_SEAL_SHRINK | unix.F_SEAL_GROW | unix.F_SEAL_SEAL
	if _, err := unix.FcntlInt(f.Fd(), unix.F_ADD_SEALS, seals); err != nil {
		return nil, fmt.Errorf("seal restricted exec helper: %w", err)
	}
	return os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", fd), unix.O_PATH, 0)
}

func checkForegroundHelper(exe *os.File, dumpMode string) error {
	if dumpMode != "0" && dumpMode != "2" {
		return errors.New("restricted exec requires fs.suid_dumpable to be 0 or 2")
	}
	const msg = "restricted exec requires the static Linux build from make build-linux"
	if _, _, err := syscall.AllThreadsSyscall(syscall.SYS_GETPID, 0, 0, 0); err != 0 {
		return fmt.Errorf("%s: %w", msg, err)
	}
	if err := process.CheckStaticELF(exe); err != nil {
		return fmt.Errorf("%s: %w", msg, err)
	}
	return nil
}

func runForegroundExec(cmd *exec.Cmd) error {
	reader, control, err := os.Pipe()
	if err != nil {
		return err
	}
	defer control.Close()
	cmd.ExtraFiles = append(cmd.ExtraFiles, reader)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := cmd.Start(); err != nil {
		reader.Close()
		return err
	}
	reader.Close()
	stop := forwardSignals(func(sig os.Signal) { _, _ = control.Write([]byte{byte(sig.(syscall.Signal))}) }, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()
	return cmd.Wait()
}
