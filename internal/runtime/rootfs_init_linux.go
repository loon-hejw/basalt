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

func pivotRoot(newRoot string) error {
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
	if err := syscall.Chdir("/"); err != nil {
		return fmt.Errorf("chdir to new root: %w", err)
	}
	const oldRoot = "/.pivot_old"
	if err := syscall.Unmount(oldRoot, syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("unmount old root: %w", err)
	}
	if err := os.Remove(oldRoot); err != nil {
		return fmt.Errorf("remove old root dir: %w", err)
	}
	return nil
}

func mountContainerFilesystems() error {
	for _, m := range []struct{ src, dst, fstype string }{{"proc", "/proc", "proc"}, {"sysfs", "/sys", "sysfs"}} {
		if err := os.MkdirAll(m.dst, 0555); err != nil {
			return fmt.Errorf("mkdir %s: %w", m.dst, err)
		}
		if err := syscall.Mount(m.src, m.dst, m.fstype, 0, ""); err != nil {
			return fmt.Errorf("mount %s: %w", m.dst, err)
		}
	}
	return nil
}

func installDevNodes(devices []*os.File) error {
	if err := os.MkdirAll("/dev", 0755); err != nil {
		return fmt.Errorf("mkdir /dev: %w", err)
	}
	defer unix.Umask(unix.Umask(0))
	mode := uint32(unix.S_IFCHR | 0o666)
	for i, d := range standardDevNodes {
		if len(devices) > 0 {
			f, e := os.OpenFile(d.Path, os.O_CREATE|os.O_EXCL, 0600)
			if e != nil {
				return e
			}
			f.Close()
			if e = unix.Mount(fmt.Sprintf("/proc/self/fd/%d", devices[i].Fd()), d.Path, "", unix.MS_BIND, ""); e != nil {
				return e
			}
			continue
		}
		if err := unix.Mknod(d.Path, mode, int(unix.Mkdev(d.Major, d.Minor))); err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("mknod %s: %w", d.Path, err)
		}
	}
	for link, target := range devSymlinks {
		if err := os.Symlink(target, link); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("symlink %s: %w", link, err)
		}
	}
	return nil
}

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
	if err := syscall.Mount("cgroup2", cgroup2Dir, "cgroup2", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""); err != nil {
		return fmt.Errorf("mount cgroup2: %w", err)
	}
	return nil
}
