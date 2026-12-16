package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/hejw/likedocker/internal/core/process"
	"github.com/hejw/likedocker/internal/policy"
	"github.com/hejw/likedocker/internal/volume"
	"golang.org/x/sys/unix"
)

// InitMain is the entrypoint executed inside the new namespaces. It sets up
// the container environment and then exec's the user command, replacing this
// process so the user command becomes PID 1 in the new PID namespace.
func InitMain() error {
	userArgs, err := parseInitArgs(os.Args)
	if err != nil {
		return err
	}

	// Set hostname (UTS namespace is already isolated by the parent).
	//    Empty value means "no hostname requested" — skip rather than
	//    calling sethostname("").
	if hn := os.Getenv(envHostname); hn != "" {
		if err := syscall.Sethostname([]byte(hn)); err != nil {
			return fmt.Errorf("set hostname: %w", err)
		}
	}

	// Make mount propagation private so our mounts don't leak to the host.
	//    Equivalent to: mount --make-rprivate /
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make mount propagation private: %w", err)
	}

	// Bind-mount volumes, then switch to the container's own rootfs. Volume
	//    bind mounts happen in this (private) mount namespace BEFORE pivot_root:
	//    each volume is bound to <rootfs>/<target> so it appears at /<target>
	//    after the pivot. Without a rootfs (no --image) we bind directly at the
	//    target on the current root.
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
				fd, e := unix.Open(d.path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				if e != nil {
					return e
				}
				f := os.NewFile(uintptr(fd), d.path)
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
		if os.Getenv("LIKEDOCKER_RESTRICTED") == "1" {
			if err := os.MkdirAll("/dev", 0755); err != nil {
				return err
			}
			dev, err := os.Lstat("/dev")
			if err != nil || !dev.IsDir() {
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
	} else {
		if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
			return fmt.Errorf("mount /proc: %w", err)
		}
	}

	if err := maybeMountCgroup2(); err != nil {
		return fmt.Errorf("mount cgroup2: %w", err)
	}

	if os.Getenv(envSyncWait) != "" {
		pipe := os.NewFile(syncFD, "likedocker-sync")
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
	if os.Getenv("LIKEDOCKER_RESTRICTED") == "1" {
		return supervisePayload(userArgs)
	}
	return execUser(userArgs, nil)
}

func execUser(userArgs []string, control *os.File) error {
	finalEnv := mergeEnv(os.Environ(),
		decodeEnvJSON(os.Getenv(envImage)),
		decodeEnvJSON(os.Getenv(envExplicit)))

	// Resolve the user binary against the MERGED PATH (the image PATH must win,
	// e.g. golang's /usr/local/go/bin), so set the process PATH before LookPath.
	for _, kv := range finalEnv {
		if strings.HasPrefix(kv, "PATH=") {
			os.Setenv("PATH", kv[len("PATH="):])
			break
		}
	}

	// An explicit working directory is required. A missing image default emits a warning.
	if wd := os.Getenv(envWorkdir); wd != "" {
		if err := os.Chdir(wd); err != nil {
			if os.Getenv(envRequireWorkdir) != "" {
				return fmt.Errorf("enter working directory %q: %w", wd, err)
			}
			fmt.Fprintf(os.Stderr, "likedocker: warning: chdir %q: %v\n", wd, err)
		}
	}

	binary, err := exec.LookPath(userArgs[0])
	if err != nil {
		return fmt.Errorf("look up command %q: %w", userArgs[0], err)
	}
	if os.Getenv("LIKEDOCKER_PAYLOAD_READY") == "1" {
		f := os.NewFile(4, "ready")
		if _, err = f.Write([]byte{syncReady}); err != nil {
			return err
		}
		f.Close()
	}
	if control == nil {
		return syscall.Exec(binary, userArgs, finalEnv)
	}
	cmd := &exec.Cmd{Path: binary, Args: userArgs, Env: finalEnv, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
		SysProcAttr: &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}}
	if os.Getenv("LIKEDOCKER_EXEC_TTY") == "1" {
		cmd.SysProcAttr.Setpgid = false
		cmd.SysProcAttr.Setsid = true
		cmd.SysProcAttr.Setctty = true
		cmd.SysProcAttr.Ctty = 0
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
		// The zombie leader still reserves the group ID while foreground descendants exit.
		err = unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		if errors.Is(err, unix.ESRCH) {
			err = nil
		}
	}
	return errors.Join(err, cmd.Wait())
}

// openVolumeTarget pins every component to the image root while creating the mount point.
func openVolumeTarget(rootfs, target string) (*os.File, error) {
	return openVolumeTargetMode(rootfs, target, true)
}

func openVolumeTargetMode(rootfs, target string, isDir bool) (*os.File, error) {
	if !filepath.IsAbs(target) || target != filepath.Clean(target) || target == "/" {
		return nil, fmt.Errorf("invalid volume target %q", target)
	}
	if rootfs == "" {
		rootfs = "/"
	}
	const dirFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	const fileFlags = unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(rootfs, dirFlags, 0)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimPrefix(target, "/"), "/")
	for i, part := range parts {
		last := i == len(parts)-1
		if last && !isDir {
			next, err := unix.Openat(fd, part, fileFlags, 0)
			if err == unix.ENOENT {
				created, cerr := unix.Openat(fd, part, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0644)
				if cerr == nil {
					unix.Close(created)
					next, err = unix.Openat(fd, part, fileFlags, 0)
				} else if cerr == unix.EEXIST {
					next, err = unix.Openat(fd, part, fileFlags, 0)
				} else {
					err = cerr
				}
			}
			unix.Close(fd)
			if err != nil {
				return nil, fmt.Errorf("open mount target %s: %w", target, err)
			}
			var st unix.Stat_t
			if err := unix.Fstat(next, &st); err != nil {
				unix.Close(next)
				return nil, fmt.Errorf("stat mount target %s: %w", target, err)
			}
			if st.Mode&unix.S_IFMT != unix.S_IFREG {
				unix.Close(next)
				return nil, fmt.Errorf("mount target %s must be a regular file", target)
			}
			return os.NewFile(uintptr(next), target), nil
		}
		next, err := unix.Openat(fd, part, dirFlags, 0)
		if err == unix.ENOENT {
			err = unix.Mkdirat(fd, part, 0755)
			if err == nil || err == unix.EEXIST {
				next, err = unix.Openat(fd, part, dirFlags, 0)
			}
		}
		unix.Close(fd)
		if err != nil {
			return nil, fmt.Errorf("open mount target %s: %w", target, err)
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), target), nil
}

func bindVolumes(rootfs string, mounts []volume.Mount) error {
	var ns *os.File
	restricted := os.Getenv("LIKEDOCKER_RESTRICTED") == "1"
	hostUserNS := os.Getenv(envHostUserNS) == "1"
	for _, m := range mounts {
		info, err := os.Stat(m.Source)
		if err != nil {
			return fmt.Errorf("bind mount %s: %w", m.Target, err)
		}
		isDir := info.IsDir()
		if restricted && !isDir && !info.Mode().IsRegular() {
			return fmt.Errorf("bind mount %s: source %q must be a directory or regular file", m.Target, m.Source)
		}
		target, err := openVolumeTargetMode(rootfs, m.Target, isDir)
		if err != nil {
			return err
		}
		if m.Named && (rootlessService() || hostUserNS) {
			err = bindRestrictedHost(m.Source, target, isDir)
		} else if m.Named && restricted {
			if ns == nil {
				// FDs 3 and 4 carry startup synchronization. The parent
				// creates fd 5 while /proc still addresses host PIDs.
				ns = os.NewFile(5, "volume user namespace")
				defer ns.Close()
			}
			err = bindMappedVolume(m.Source, target, ns)
		} else if restricted {
			err = bindRestrictedHost(m.Source, target, isDir)
		} else {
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
	openFlags := uint(unix.OPEN_TREE_CLONE | unix.OPEN_TREE_CLOEXEC)
	attrFlags := uint(unix.AT_EMPTY_PATH)
	if isDir {
		openFlags |= unix.AT_RECURSIVE
		attrFlags |= unix.AT_RECURSIVE
	}
	fd, err := unix.OpenTree(unix.AT_FDCWD, source, openFlags)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	attr := unix.MountAttr{Attr_set: unix.MOUNT_ATTR_NODEV | unix.MOUNT_ATTR_NOSUID}
	if err = unix.MountSetattr(fd, "", attrFlags, &attr); err != nil {
		return err
	}
	return unix.MoveMount(fd, "", int(target.Fd()), "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH)
}
