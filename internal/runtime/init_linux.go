package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/volume"
	"golang.org/x/sys/unix"
)

func InitMain() error {
	userArgs, err := parseInitArgs(os.Args)
	if err != nil {
		return err
	}
	if hn := os.Getenv(envHostname); hn != "" {
		if err := syscall.Sethostname([]byte(hn)); err != nil {
			return fmt.Errorf("set hostname: %w", err)
		}
	}
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make mount propagation private: %w", err)
	}
	rootfs := os.Getenv(envRootfs)
	mounts, err := parseMountsEnv()
	if err != nil {
		return err
	}
	if err := bindVolumes(rootfs, mounts); err != nil {
		return err
	}
	if rootfs != "" {
		var devices []*os.File
		if rootlessService() {
			for _, d := range standardDevNodes {
				fd, e := unix.Open(d.Path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				if e != nil {
					return e
				}
				f := os.NewFile(uintptr(fd), d.Path)
				devices = append(devices, f)
				defer f.Close()
			}
		}
		if err := pivotRoot(rootfs); err != nil {
			return fmt.Errorf("pivot root: %w", err)
		}
		if err := mountContainerFilesystems(); err != nil {
			return fmt.Errorf("mount container filesystems: %w", err)
		}
		if os.Getenv("BASALT_RESTRICTED") == "1" {
			if err := os.MkdirAll("/dev", 0755); err != nil {
				return err
			}
			if dev, err := os.Lstat("/dev"); err != nil || !dev.IsDir() {
				return fmt.Errorf("expected an image directory at /dev")
			}
			if err := unix.Mount("tmpfs", "/dev", "tmpfs", unix.MS_NOSUID|unix.MS_NOEXEC, "mode=0755,size=1m"); err != nil {
				return err
			}
			if err := os.Mkdir("/dev/shm", 0755); err != nil {
				return err
			}
			if err := unix.Mount("tmpfs", "/dev/shm", "tmpfs", unix.MS_NOEXEC|unix.MS_NOSUID|unix.MS_NODEV, "mode=1777,size=64m"); err != nil {
				return err
			}
			if err := unix.MountSetattr(unix.AT_FDCWD, "/sys", 0, &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NODEV | unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NOEXEC}); err != nil {
				return err
			}
		}
		if err := installDevNodes(devices); err != nil {
			return fmt.Errorf("create device nodes: %w", err)
		}
	} else if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
		return fmt.Errorf("mount /proc: %w", err)
	}
	if err := maybeMountCgroup2(); err != nil {
		return fmt.Errorf("mount cgroup2: %w", err)
	}
	if os.Getenv(envSyncWait) != "" {
		pipe := os.NewFile(syncFD, "basalt-sync")
		if pipe == nil {
			return fmt.Errorf("missing sync pipe")
		}
		err := waitForParent(pipe)
		if err == nil && os.Getenv(envServicePolicy) != "" {
			var p policy.Policy
			if err = json.Unmarshal([]byte(os.Getenv(envServicePolicy)), &p); err == nil && len(p.Secrets) > 0 {
				err = installServiceCA(pipe)
			}
		}
		pipe.Close()
		if err != nil {
			return err
		}
	}
	if os.Getenv("BASALT_RESTRICTED") == "1" {
		return supervisePayload(userArgs)
	}
	return execUser(userArgs, nil)
}

func execUser(userArgs []string, control *os.File) error {
	finalEnv := mergeEnv(os.Environ(), decodeEnvJSON(os.Getenv(envImage)), decodeEnvJSON(os.Getenv(envExplicit)))
	for _, kv := range finalEnv {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			os.Setenv("PATH", v)
			break
		}
	}
	if wd := os.Getenv(envWorkdir); wd != "" {
		if err := os.Chdir(wd); err != nil {
			if os.Getenv(envRequireWorkdir) != "" {
				return fmt.Errorf("enter working directory %q: %w", wd, err)
			}
			fmt.Fprintf(os.Stderr, "basalt: warning: chdir %q: %v\n", wd, err)
		}
	}
	binary, err := exec.LookPath(userArgs[0])
	if err != nil {
		return fmt.Errorf("look up command %q: %w", userArgs[0], err)
	}
	if os.Getenv("BASALT_PAYLOAD_READY") == "1" {
		f := os.NewFile(4, "ready")
		if _, err = f.Write([]byte{syncReady}); err != nil {
			return err
		}
		f.Close()
	}
	if control == nil {
		return syscall.Exec(binary, userArgs, finalEnv)
	}
	cmd := &exec.Cmd{
		Path: binary, Args: userArgs, Env: finalEnv, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
		SysProcAttr: &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL},
	}
	if os.Getenv("BASALT_EXEC_TTY") == "1" {
		cmd.SysProcAttr.Setpgid, cmd.SysProcAttr.Setsid, cmd.SysProcAttr.Setctty, cmd.SysProcAttr.Ctty = false, true, true, 0
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var b [1]byte
		for {
			if _, err := io.ReadFull(control, b[:]); err != nil {
				if !errors.Is(err, os.ErrClosed) {
					_ = unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
				}
				return
			}
			_ = unix.Kill(-cmd.Process.Pid, syscall.Signal(b[0]))
		}
	}()
	err = process.WaitExited(cmd.Process.Pid)
	control.Close()
	<-done
	if err == nil {
		if err = unix.Kill(-cmd.Process.Pid, unix.SIGKILL); errors.Is(err, unix.ESRCH) {
			err = nil
		}
	}
	return errors.Join(err, cmd.Wait())
}

func openVolumeTarget(rootfs, target string) (*os.File, error) {
	return safefs.OpenMountTarget(rootfs, target, true)
}

func bindVolumes(rootfs string, mounts []volume.Mount) error {
	var ns *os.File
	restricted, hostUserNS := os.Getenv("BASALT_RESTRICTED") == "1", os.Getenv(envHostUserNS) == "1"
	for _, m := range mounts {
		info, err := os.Stat(m.Source)
		if err != nil {
			return fmt.Errorf("bind mount %s: %w", m.Target, err)
		}
		isDir := info.IsDir()
		if restricted && !isDir && !info.Mode().IsRegular() {
			return fmt.Errorf("bind mount %s: source %q must be a directory or regular file", m.Target, m.Source)
		}
		target, err := safefs.OpenMountTarget(rootfs, m.Target, isDir)
		if err != nil {
			return err
		}
		switch {
		case m.Named && restricted && !rootlessService() && !hostUserNS:
			if ns == nil {
				ns = os.NewFile(5, "volume user namespace")
				defer ns.Close()
			}
			err = bindMappedVolume(m.Source, target, ns)
		case restricted:
			err = bindRestrictedHost(m.Source, target, isDir)
		default:
			flags := uintptr(unix.MS_BIND)
			if isDir {
				flags |= unix.MS_REC
			}
			err = unix.Mount(m.Source, fmt.Sprintf("/proc/self/fd/%d", target.Fd()), "", flags, "")
		}
		target.Close()
		if err != nil {
			return fmt.Errorf("bind mount %s: %w", m.Target, err)
		}
	}
	return nil
}

func bindRestrictedHost(source string, target *os.File, isDir bool) error {
	openFlags, attrFlags := uint(unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC), uint(0)
	if isDir {
		openFlags |= unix.AT_RECURSIVE
		attrFlags |= unix.AT_RECURSIVE
	}
	return safefs.CloneMount(source, openFlags, &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_NODEV | unix.MOUNT_ATTR_NOSUID}, attrFlags, int(target.Fd()), "")
}
