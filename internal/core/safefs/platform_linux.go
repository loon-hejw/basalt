package safefs

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func descriptorPath(f *os.File) (string, error) {
	return os.Readlink("/proc/self/fd/" + strconv.Itoa(int(f.Fd())))
}

// OpenPhysicalDirectory pins a directory without following any symbolic links.
func OpenPhysicalDirectory(path string) (*os.File, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_CLOEXEC | unix.O_DIRECTORY | unix.O_NOFOLLOW,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, &os.PathError{Op: "open physical directory", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// OpenMountTarget pins every component under rootfs without following symlinks, creating missing targets.
func OpenMountTarget(rootfs, target string, isDir bool) (*os.File, error) {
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
		if i == len(parts)-1 && !isDir {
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
			if err = unix.Mkdirat(fd, part, 0755); err == nil || err == unix.EEXIST {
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

// CloneMount clones src via OpenTree, applies attr if non-nil, and attaches it to targetFD (or targetPath if targetFD < 0).
func CloneMount(src string, openFlags uint, attr *unix.MountAttr, attrFlags uint, targetFD int, targetPath string) error {
	fd, err := unix.OpenTree(unix.AT_FDCWD, src, openFlags)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if attr != nil {
		if err := unix.MountSetattr(fd, "", unix.AT_EMPTY_PATH|attrFlags, attr); err != nil {
			return err
		}
	}
	if targetFD >= 0 {
		return unix.MoveMount(fd, "", targetFD, "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH)
	}
	return unix.MoveMount(fd, "", unix.AT_FDCWD, targetPath, unix.MOVE_MOUNT_F_EMPTY_PATH)
}
