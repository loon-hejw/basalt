package isolation

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/procman"
	"golang.org/x/sys/unix"
)

func Init() error {
	runtime.LockOSThread()
	if os.Getpid() != 1 || os.Geteuid() != 1000 {
		return errors.New("sandbox init requires a private PID and user namespace")
	}
	var c Config
	if err := json.Unmarshal([]byte(os.Getenv("BASALT_SANDBOX_INIT")), &c); err != nil {
		return err
	}
	if err := safefs.WorkspaceTarget(c.WorkspaceTarget); err != nil {
		return err
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("private mounts: %w", err)
	}
	if err := unix.Sethostname([]byte("sandbox")); err != nil {
		return err
	}
	if err := loopback(); err != nil {
		return fmt.Errorf("enable private loopback: %w", err)
	}
	var helper *os.File
	if c.Resident {
		var err error
		helper, err = openProcessHelper()
		if err != nil {
			return err
		}
		defer helper.Close()
	}
	if err := c.rootfs(); err != nil {
		return fmt.Errorf("prepare sandbox root: %w", err)
	}
	if c.Resident {
		return serveProcesses(c, helper)
	}
	if err := c.maskWorkload(); err != nil {
		return err
	}
	return enterWorkload(c)
}

func (c Config) maskWorkload() error {
	if err := policy.MaskProc(); err != nil {
		return err
	}
	var cachePaths []string
	for _, e := range c.CacheMounts {
		cachePaths = append(cachePaths, e.Target())
	}
	masks := policy.Policy{DenyRead: c.DenyRead}
	if err := masks.ValidateMasks(c.WritableLayer != "", c.WorkspaceTarget, cachePaths); err != nil {
		return err
	}
	if err := policy.MaskReadPaths(c.DenyRead, c.WorkspaceTarget); err != nil {
		return err
	}
	return nil
}

func enterWorkload(c Config) error {
	drop := policy.DropPrivileges
	if c.Resident {
		drop = policy.DropProcessPrivileges
	}
	if err := drop(); err != nil {
		return fmt.Errorf("drop sandbox privileges: %w", err)
	}
	if c.StackLandlock && LandlockABI() >= 3 {
		grants := []grant{{"/", c.WritableLayer != ""}, {"/workspace", true}, {"/home/sandbox", true}, {"/tmp", true}, {"/dev/shm", true}, {"/dev/null", true}, {"/dev/zero", true}, {"/dev/tty", true}, {"/dev/full", true}}
		if c.WorkspaceTarget != "" && c.WorkspaceTarget != "/workspace" {
			grants = append(grants, grant{c.WorkspaceTarget, true})
		}
		for _, cache := range c.CacheMounts {
			grants = append(grants, grant{cache.Target(), cache.Mode != "readonly"})
		}
		if err := restrictFiles(grants, false); err != nil {
			return err
		}
	}
	if err := policy.RestrictSyscalls(); err != nil {
		return fmt.Errorf("apply sandbox seccomp: %w", err)
	}
	if err := os.Chdir(c.WorkingDir); err != nil {
		return err
	}
	if c.Probe {
		return os.WriteFile("isolation-proof", []byte("ok"), 0600)
	}
	var ready *os.File
	if c.ProcessHandle {
		var err error
		ready, err = procman.InitReadyFile()
		if err != nil {
			return err
		}
		defer ready.Close()
	}
	os.Clearenv()
	for _, e := range c.Env {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			return fmt.Errorf("invalid environment entry %q", k)
		}
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	if c.ProxySocket != "" && !c.Resident {
		args := []string{"/run/basalt-proxy"}
		c.Args = append(args, c.Args...)
	}
	if len(c.Args) == 0 {
		return errors.New("empty sandbox command")
	}
	path, err := exec.LookPath(c.Args[0])
	if err != nil {
		return err
	}
	if c.ProcessHandle {
		return procman.RunAsInit(path, c.Args, os.Environ(), ready)
	}
	return unix.Exec(path, c.Args, os.Environ())
}

func loopback() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	req, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err = unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, req); err != nil {
		return err
	}
	req.SetUint16(req.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, req)
}

func (c Config) rootfs() error {
	if err := unix.Mount("tmpfs", c.Scratch, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0755"); err != nil {
		return err
	}
	root := filepath.Join(c.Scratch, "root")
	if err := os.Mkdir(root, 0755); err != nil {
		return err
	}
	if c.PreparedRoot != "" {
		if err := unix.Mount(c.PreparedRoot, root, "", unix.MS_BIND, ""); err != nil {
			return err
		}
	} else if c.ImageRoot != "" {
		layer := c.WritableLayer
		if layer == "" {
			layer = c.Scratch
			for _, name := range []string{"upper", "work"} {
				if err := os.Mkdir(filepath.Join(c.Scratch, name), 0700); err != nil {
					return err
				}
			}
		}
		var err error
		if len(c.ImageLayers) != 0 {
			err = image.MountLowers(c.ImageLayers, filepath.Join(layer, "upper"), filepath.Join(layer, "work"), root, nil, true)
		} else {
			err = mountOverlay(c.ImageRoot, layer, root)
		}
		if err != nil {
			return err
		}
	} else {
		if err := unix.Mount("tmpfs", root, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0755"); err != nil {
			return err
		}
		for _, name := range []string{"usr", "etc"} {
			if err := bind(root, filepath.Join(c.BundleRoot, name), "/"+name, true); err != nil {
				return err
			}
		}
		dirs := []string{"bin", "lib", "sbin"}
		if runtime.GOARCH == "amd64" {
			dirs = append(dirs, "lib64")
		}
		for _, name := range dirs {
			if err := os.Symlink("usr/"+name, filepath.Join(root, name)); err != nil {
				return err
			}
		}
	}
	for _, name := range []string{"/dev", "/proc", "/run"} {
		dest, err := mountPoint(root, name, true)
		if err != nil {
			return err
		}
		kind, flags, opts := "tmpfs", uintptr(unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC), "mode=0755,size=1m"
		if name == "/proc" {
			kind, flags, opts = "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC|unix.MS_RDONLY, ""
		}
		if err := unix.Mount(kind, dest, kind, flags, opts); err != nil {
			return err
		}
	}
	for _, name := range []string{"null", "zero", "full", "random", "urandom", "tty"} {
		if err := bind(root, "/dev/"+name, "/dev/"+name, false); err != nil {
			return err
		}
	}
	if c.Resident {
		if err := bind(root, c.WorkspaceParent, workspaceSource, false); err != nil {
			return err
		}
		pts, err := mountPoint(root, "/dev/pts", true)
		if err != nil {
			return err
		}
		if err = unix.Mount("devpts", pts, "devpts", unix.MS_NOSUID|unix.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620,gid=1000"); err != nil {
			return err
		}
		if err = os.Symlink("pts/ptmx", filepath.Join(root, "dev/ptmx")); err != nil {
			return err
		}
		for _, m := range c.ProcessCaches {
			if _, err := mountPoint(root, m.Target(), true); err != nil {
				return err
			}
		}
	}
	for i, name := range []string{"stdin", "stdout", "stderr"} {
		if err := os.Symlink(fmt.Sprintf("/proc/self/fd/%d", i), filepath.Join(root, "dev", name)); err != nil {
			return err
		}
	}
	if err := os.Symlink("/proc/self/fd", filepath.Join(root, "dev/fd")); err != nil {
		return err
	}
	shm, err := mountPoint(root, "/dev/shm", true)
	if err != nil {
		return err
	}
	if err = unix.Mount("tmpfs", shm, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=1777,size=64m"); err != nil {
		return err
	}
	// Bind from this mount namespace. The inherited descriptor identifies the
	// expected inode but still refers to the parent's mount namespace.
	expected := os.NewFile(3, "workspace")
	defer expected.Close()
	original, err := expected.Stat()
	if err != nil {
		return err
	}
	pinned, err := safefs.OpenPhysicalDirectory(c.Workspace)
	if err != nil {
		return err
	}
	defer pinned.Close()
	info, err := pinned.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(original, info) {
		return errors.New("workspace changed before bind")
	}
	workspaceFD := fmt.Sprintf("/proc/self/fd/%d", pinned.Fd())
	workspaceMount := func(target string) error {
		// A resident launch binds the current workspace in each workload's
		// private namespace, after any exchange of the session's draft.
		if c.Resident {
			_, err := mountPoint(root, target, true)
			return err
		}
		return bind(root, workspaceFD, target, false)
	}
	if err := workspaceMount("/workspace"); err != nil {
		return err
	}
	for _, m := range [][2]string{{c.Home, "/home/sandbox"}, {c.Temp, "/tmp"}} {
		if err := bind(root, m[0], m[1], false); err != nil {
			return err
		}
	}
	for _, cache := range c.CacheMounts {
		if err := bind(root, cache.Dir, cache.Target(), cache.Mode == "readonly"); err != nil {
			return err
		}
	}
	if c.WorkspaceTarget != "" && c.WorkspaceTarget != "/workspace" {
		if err := workspaceMount(c.WorkspaceTarget); err != nil {
			return err
		}
	}
	if c.CAFile != "" {
		if err := bind(root, c.CAFile, "/run/basalt-trust/ca.pem", true); err != nil {
			return err
		}
	}
	if c.ProxySocket != "" {
		if err := bind(root, c.ProxySocket, netutil.NativeProxySocket, true); err != nil {
			return err
		}
		if err := bind(root, c.ProxyBinary, "/run/basalt-proxy", true); err != nil {
			return err
		}
	}
	// Seal the parent mounts only. Shared memory stays writable and the
	// separately bound proxy binary retains its executable mount.
	for _, name := range []string{"dev", "run"} {
		if err := unix.MountSetattr(unix.AT_FDCWD, filepath.Join(root, name), 0, &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_RDONLY}); err != nil {
			return fmt.Errorf("seal /%s: %w", name, err)
		}
	}
	if c.WritableLayer == "" {
		if err = unix.Mount("", root, "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY|unix.MS_NODEV|unix.MS_NOSUID, ""); err != nil {
			return err
		}
	}
	if err = os.Chdir(root); err != nil {
		return err
	}
	if err = unix.PivotRoot(".", "."); err != nil {
		return err
	}
	if err = unix.Unmount(".", unix.MNT_DETACH); err != nil {
		return err
	}
	return os.Chdir("/")
}

// Mount destinations in an OCI root must be physical children of the private root.
func mountPoint(root, absolute string, dir bool) (string, error) {
	if !filepath.IsAbs(absolute) || filepath.Clean(absolute) != absolute || absolute == "/" {
		return "", fmt.Errorf("invalid sandbox mount %q", absolute)
	}
	path := root
	parts := strings.Split(strings.TrimPrefix(absolute, "/"), "/")
	for i, part := range parts {
		path = filepath.Join(path, part)
		wantDir := dir || i < len(parts)-1
		st, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			if wantDir {
				err = os.Mkdir(path, 0755)
			} else {
				var f *os.File
				f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err == nil {
					err = f.Close()
				}
			}
		} else if err == nil && (st.Mode()&os.ModeSymlink != 0 || st.IsDir() != wantDir) {
			return "", fmt.Errorf("invalid sandbox mount target %s", absolute)
		}
		if err != nil {
			return "", err
		}
	}
	return path, nil
}

func bind(root, source, target string, readonly bool) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	dest, err := mountPoint(root, target, info.IsDir())
	if err != nil {
		return err
	}
	// A nonrecursive bind excludes subordinate host mounts.
	if err = unix.Mount(source, dest, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind %s: %w", target, err)
	}
	flags := uint64(unix.MOUNT_ATTR_NOSUID)
	if info.Mode()&os.ModeDevice == 0 {
		flags |= unix.MOUNT_ATTR_NODEV
	}
	if readonly {
		flags |= unix.MOUNT_ATTR_RDONLY
	}
	if err = unix.MountSetattr(unix.AT_FDCWD, dest, 0, &unix.MountAttr{Attr_set: flags}); err != nil {
		return fmt.Errorf("restrict %s: %w", target, err)
	}
	return nil
}

func mountOverlay(lower, layer, root string) error {
	escape := strings.NewReplacer("\\", "\\\\", ",", "\\,", ":", "\\:")
	opts := "userxattr,index=off,metacopy=off,redirect_dir=nofollow,lowerdir=" + escape.Replace(lower) + ",upperdir=" + escape.Replace(filepath.Join(layer, "upper")) + ",workdir=" + escape.Replace(filepath.Join(layer, "work"))
	if err := unix.Mount("overlay", root, "overlay", unix.MS_NOSUID|unix.MS_NODEV, opts); err != nil {
		return fmt.Errorf("rootless overlay: %w", err)
	}
	return nil
}
