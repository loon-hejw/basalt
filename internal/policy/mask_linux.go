package policy

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func MaskReadPaths(denied []string, workspaceAt string) error {
	for _, dir := range []string{"/proc", "/proc/self/fd"} {
		fd, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		var fs unix.Statfs_t
		err = unix.Fstatfs(fd, &fs)
		unix.Close(fd)
		if err != nil {
			return err
		}
		if fs.Type != unix.PROC_SUPER_MAGIC {
			return fmt.Errorf("%s must be procfs for mount masks", dir)
		}
	}
	null, err := unix.Open("/dev/null", unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(null)
	var dev unix.Stat_t
	if err := unix.Fstat(null, &dev); err != nil {
		return err
	}
	if dev.Mode&unix.S_IFMT != unix.S_IFCHR || unix.Major(uint64(dev.Rdev)) != 1 || unix.Minor(uint64(dev.Rdev)) != 3 {
		return errors.New("mount masks require the null character device")
	}
	root, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	var masked Policy
	for _, name := range denied {
		if !masked.PermitsRead(name) {
			continue
		}
		targets := []string{name}
		if workspaceAt != "" && workspaceAt != "/workspace" {
			for _, pair := range [][2]string{{"/workspace", workspaceAt}, {workspaceAt, "/workspace"}} {
				if name == pair[0] || strings.HasPrefix(name, pair[0]+"/") {
					targets = append(targets, path.Join(pair[1], strings.TrimPrefix(name, pair[0])))
				}
			}
		}
		for _, target := range targets {
			if err := mask(root, null, target); err != nil {
				return fmt.Errorf("enforce deny_read %q: %w", target, err)
			}
		}
		masked.DenyRead = append(masked.DenyRead, targets...)
	}
	return nil
}

func mask(root, null int, name string) error {
	fd, err := unix.Openat2(root, name, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("path must exist to install a Linux mount mask")
		}
		return err
	}
	defer unix.Close(fd)
	dest := "/proc/self/fd/" + strconv.Itoa(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		return unix.Mount("tmpfs", dest, "tmpfs", unix.MS_RDONLY|unix.MS_NODEV|unix.MS_NOEXEC|unix.MS_NOSUID, "mode=000,size=4096")
	}
	return unix.Mount("/proc/self/fd/"+strconv.Itoa(null), dest, "", unix.MS_BIND, "")
}

func MaskProc() error {
	var present []string
	for _, name := range []string{"/proc/acpi", "/proc/asound", "/proc/kcore", "/proc/keys", "/proc/latency_stats", "/proc/sched_debug", "/proc/scsi", "/proc/timer_list", "/proc/timer_stats"} {
		if _, err := os.Lstat(name); err == nil {
			present = append(present, name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return MaskReadPaths(present, "")
}
