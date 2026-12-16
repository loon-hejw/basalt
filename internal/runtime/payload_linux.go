package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/hejw/likedocker/internal/policy"
	"golang.org/x/sys/unix"
)

const PayloadInit = "__service_init"
const PayloadExec = "__service_exec"
const execControlFD = 4

// The manager has already mounted the root and attached the bridge. Only the
// trusted supervisor retains host credentials. The workload owns a nested PID
// and user namespace; each container has its own subordinate UID and GID ranges.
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
	cmd.Env = append(os.Environ(), "LIKEDOCKER_PAYLOAD_READY=1")
	if os.Getenv(envHostUserNS) == "1" {
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags: unix.CLONE_NEWPID | unix.CLONE_NEWNS,
			Pdeathsig:  syscall.SIGKILL,
		}
	} else {
		ids, err := serviceMapping()
		if err != nil {
			return err
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWUSER | unix.CLONE_NEWPID | unix.CLONE_NEWNS,
			UidMappings: serviceMap(ids.UID), GidMappings: serviceMap(ids.GID), GidMappingsEnableSetgroups: false, Credential: &syscall.Credential{NoSetGroups: true}, Pdeathsig: syscall.SIGKILL}
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// Supplementary host groups survive user namespace creation. Clear them on
	// the supervisor thread before Go clones the payload.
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
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	if err = cmd.Start(); err != nil {
		return err
	}
	ready.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case sig := <-sigs:
			_ = cmd.Process.Signal(sig)
		case err := <-done:
			var e *exec.ExitError
			if errors.As(err, &e) {
				code := e.ExitCode()
				if code < 0 {
					code = 128 + int(e.Sys().(syscall.WaitStatus).Signal())
				}
				os.Exit(code)
			}
			return err
		}
	}
}

func Payload(args []string, init bool) error {
	runtime.LockOSThread()
	// fd 3 is the trusted executable pinned by the launcher.
	unix.CloseOnExec(3)
	var caps []string
	if raw := os.Getenv(envCapabilities); raw != "" {
		if err := json.Unmarshal([]byte(raw), &caps); err != nil {
			return fmt.Errorf("parse capabilities: %w", err)
		}
		var err error
		caps, err = policy.NormalizeCapabilities(caps)
		if err != nil {
			return err
		}
	}
	drop := func() error { return policy.DropPrivilegesWithCaps(caps) }
	if !init {
		if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
			return err
		}
		if err := unix.Setresgid(0, 0, 0); err != nil {
			return err
		}
		if err := unix.Setresuid(0, 0, 0); err != nil {
			return err
		}
		drop = func() error { return policy.DropProcessPrivilegesWithCaps(caps) }
		unix.Close(3)
		unix.CloseOnExec(execControlFD)
	}
	if init {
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
	// A pollable read lets a normally exiting command stop the signal reader.
	if err := unix.SetNonblock(execControlFD, true); err != nil {
		return err
	}
	control := os.NewFile(execControlFD, "foreground exec control")
	defer control.Close()
	return execUser(args, control)
}

// Discover the supervisor's direct namespace-init child. Pin its proc directory
// before nsenter so an exiting container cannot redirect the exec to a reused PID.
func payloadProc(parent int) (*os.File, error) {
	threads, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", parent))
	if err != nil {
		return nil, err
	}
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
					if value, ok := strings.CutPrefix(ln, "PPid:"); ok {
						child = strings.TrimSpace(value) == strconv.Itoa(parent)
					}
					if value, ok := strings.CutPrefix(ln, "NSpid:"); ok {
						ids := strings.Fields(value)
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
