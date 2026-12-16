package runtime

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// pivotRoot makes newRoot the root of the current mount namespace and detaches
// the old root, preventing the container from escaping to the host filesystem.
func pivotRoot(newRoot string) error {
	// pivot_root requires new_root to be a mount point. Bind-mount it onto
	// itself to guarantee that.
	if err := syscall.Mount(newRoot, newRoot, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("bind mount new root: %w", err)
	}

	putOld := filepath.Join(newRoot, ".pivot_old")
	if err := os.MkdirAll(putOld, 0700); err != nil {
		return fmt.Errorf("create put_old dir: %w", err)
	}

	if err := syscall.PivotRoot(newRoot, putOld); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}

	// "/" is now newRoot. Move there before touching the old root.
	if err := syscall.Chdir("/"); err != nil {
		return fmt.Errorf("chdir to new root: %w", err)
	}

	// Detach and remove the old root mountpoint.
	oldRoot := "/.pivot_old"
	if err := syscall.Unmount(oldRoot, syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("unmount old root: %w", err)
	}
	if err := os.Remove(oldRoot); err != nil {
		return fmt.Errorf("remove old root dir: %w", err)
	}
	return nil
}

// mountContainerFilesystems mounts /proc and /sys inside the new root so that
// process and system info reflect the container's namespaces.
func mountContainerFilesystems() error {
	if err := os.MkdirAll("/proc", 0555); err != nil {
		return fmt.Errorf("mkdir /proc: %w", err)
	}
	if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
		return fmt.Errorf("mount /proc: %w", err)
	}
	if err := os.MkdirAll("/sys", 0555); err != nil {
		return fmt.Errorf("mkdir /sys: %w", err)
	}
	if err := syscall.Mount("sysfs", "/sys", "sysfs", 0, ""); err != nil {
		return fmt.Errorf("mount /sys: %w", err)
	}
	return nil
}

// makeDevNodes populates the container's /dev with the standard character
// devices and fd symlinks. Must run post-pivot_root (so /dev is the container's)
// with /proc mounted (for the fd symlinks). The container runs as real root
// (sudo) so CAP_MKNOD is available. An already-existing node is tolerated.
func makeDevNodes() error { return installDevNodes(nil) }
func installDevNodes(devices []*os.File) error {
	if err := os.MkdirAll("/dev", 0755); err != nil {
		return fmt.Errorf("mkdir /dev: %w", err)
	}
	old := unix.Umask(0)
	defer unix.Umask(old)
	mode := uint32(unix.S_IFCHR | 0o666)
	for i, d := range standardDevNodes {
		if len(devices) > 0 {
			f, e := os.OpenFile(d.path, os.O_CREATE|os.O_EXCL, 0600)
			if e != nil {
				return e
			}
			f.Close()
			if e = unix.Mount(fmt.Sprintf("/proc/self/fd/%d", devices[i].Fd()), d.path, "", unix.MS_BIND, ""); e != nil {
				return e
			}
			continue
		}
		dev := int(unix.Mkdev(d.major, d.minor))
		if err := unix.Mknod(d.path, mode, dev); err != nil {
			if errors.Is(err, unix.EEXIST) {
				continue
			}
			return fmt.Errorf("mknod %s: %w", d.path, err)
		}
	}
	for link, target := range devSymlinks {
		if err := os.Symlink(target, link); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("symlink %s: %w", link, err)
		}
	}
	return nil
}

// maybeMountCgroup2 mounts cgroup2 at /sys/fs/cgroup when the container is
// privileged (BASALT_PRIVILEGED=1) and it is not already mounted. This lets
// an inner basalt create cgroups inside an image-based (pivoted) container.
// Idempotent: a host-rootfs container already inherits the host cgroup2 mount
// and is skipped.
func maybeMountCgroup2() error {
	if os.Getenv(envPrivileged) != "1" {
		return nil
	}
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return fmt.Errorf("read /proc/mounts: %w", err)
	}
	if cgroup2Mounted(string(data)) {
		return nil
	}
	if err := os.MkdirAll(cgroup2Dir, 0755); err != nil {
		return fmt.Errorf("mkdir %s: %w", cgroup2Dir, err)
	}
	// NOSUID/NODEV/NOEXEC match how runc/docker mount cgroup2 — the cgroup
	// filesystem never legitimately holds suid/device/executable files.
	flags := uintptr(syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC)
	if err := syscall.Mount("cgroup2", cgroup2Dir, "cgroup2", flags, ""); err != nil {
		return fmt.Errorf("mount cgroup2: %w", err)
	}
	return nil
}
