package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/policy"
	"golang.org/x/sys/unix"
)

const (
	PayloadInit   = "__service_init"
	PayloadExec   = "__service_exec"
	execControlFD = 4
)

func supervisePayload(args []string) error {
	exe, err := os.Open("/proc/self/exe")
	if err != nil {
		return err
	}
	defer exe.Close()
	ready := os.NewFile(4, "payload ready")
	defer ready.Close()
	cmd := exec.Command("/proc/self/fd/3", append([]string{PayloadInit}, args...)...)
	cmd.ExtraFiles = []*os.File{exe, ready}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "BASALT_PAYLOAD_READY=1")
	if os.Getenv(envHostUserNS) == "1" {
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWPID | unix.CLONE_NEWNS, Pdeathsig: syscall.SIGKILL}
	} else {
		ids, err := serviceMapping()
		if err != nil {
			return err
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags: unix.CLONE_NEWUSER | unix.CLONE_NEWPID | unix.CLONE_NEWNS,
			UidMappings: serviceMap(ids.UID), GidMappings: serviceMap(ids.GID),
			GidMappingsEnableSetgroups: false, Credential: &syscall.Credential{NoSetGroups: true}, Pdeathsig: syscall.SIGKILL,
		}
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err = unix.Setgroups(nil); err != nil {
		if !rootlessService() || !errors.Is(err, unix.EPERM) {
			return err
		}
		groups, e := unix.Getgroups()
		if e != nil {
			return e
		}
		for _, g := range groups {
			if g != os.Getegid() {
				return errors.New("single-ID rootless service cannot drop supplementary groups")
			}
		}
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	ready.Close()
	stop := forwardSignals(func(sig os.Signal) { _ = cmd.Process.Signal(sig) }, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	err = cmd.Wait()
	stop()
	var e *exec.ExitError
	if errors.As(err, &e) {
		code, _ := process.ExitCode(e.ProcessState)
		os.Exit(code)
	}
	return err
}

func Payload(args []string, init bool) error {
	runtime.LockOSThread()
	unix.CloseOnExec(3)
	var caps []string
	if raw := os.Getenv(envCapabilities); raw != "" {
		if err := json.Unmarshal([]byte(raw), &caps); err != nil {
			return fmt.Errorf("parse capabilities: %w", err)
		}
		var err error
		if caps, err = policy.NormalizeCapabilities(caps); err != nil {
			return err
		}
	}
	drop := func() error { return policy.DropPrivilegesWithCaps(caps) }
	if !init {
		if err := errors.Join(unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0), unix.Setresgid(0, 0, 0), unix.Setresuid(0, 0, 0)); err != nil {
			return err
		}
		drop = func() error { return policy.DropProcessPrivilegesWithCaps(caps) }
		unix.Close(3)
		unix.CloseOnExec(execControlFD)
	} else {
		if os.Getpid() != 1 {
			return errors.New("expected a private PID namespace")
		}
		if err := unix.Mount("proc", "/proc", "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC|unix.MS_RDONLY, ""); err != nil {
			return fmt.Errorf("private proc: %w", err)
		}
		if err := policy.MaskProc(); err != nil {
			return err
		}
		if cfg := os.Getenv(envServicePolicy); cfg != "" {
			var p policy.Policy
			if err := json.Unmarshal([]byte(cfg), &p); err != nil {
				return err
			}
			if err := policy.MaskReadPaths(p.DenyRead, ""); err != nil {
				return err
			}
		}
	}
	if err := drop(); err != nil {
		return err
	}
	if err := policy.RestrictSyscallsWithCaps(caps); err != nil {
		return err
	}
	if init {
		return execUser(args, nil)
	}
	if err := unix.SetNonblock(execControlFD, true); err != nil {
		return err
	}
	control := os.NewFile(execControlFD, "foreground exec control")
	defer control.Close()
	return execUser(args, control)
}

func payloadProc(parent int) (*os.File, error) {
	threads, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", parent))
	if err != nil {
		return nil, err
	}
	parentStr := strconv.Itoa(parent)
	for _, thread := range threads {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%s/children", parent, thread.Name()))
		if err != nil {
			continue
		}
		for _, pid := range strings.Fields(string(data)) {
			f, err := os.Open(filepath.Join("/proc", pid))
			if err != nil {
				continue
			}
			status, err := os.ReadFile(fmt.Sprintf("/proc/self/fd/%d/status", f.Fd()))
			var init, child bool
			if err == nil {
				for ln := range strings.SplitSeq(string(status), "\n") {
					if v, ok := strings.CutPrefix(ln, "PPid:"); ok {
						child = strings.TrimSpace(v) == parentStr
					} else if v, ok := strings.CutPrefix(ln, "NSpid:"); ok {
						ids := strings.Fields(v)
						init = len(ids) > 1 && ids[len(ids)-1] == "1"
					}
				}
			}
			if init && child {
				return f, nil
			}
			f.Close()
		}
	}
	return nil, errors.New("isolated container process has exited")
}
