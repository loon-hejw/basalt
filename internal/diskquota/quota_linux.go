// Package diskquota enforces a writable directory's size with XFS project quotas.
package diskquota

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"github.com/hejw/basalt/internal/core/storage"
	"golang.org/x/sys/unix"
)

// Linux UAPI linux/dqblk_xfs.h. XFS reports limits in 512-byte blocks.
const (
	// FS_IOC_FS{GET,SET}XATTR encode struct fsxattr (28 bytes).
	fsGetXAttr      = 0x801c581f
	fsSetXAttr      = 0x401c5820
	projectQuota    = 2
	getStatus       = (('X'<<8 | 8) << 8) | projectQuota
	getQuota        = (('X'<<8 | 3) << 8) | projectQuota
	setQuota        = (('X'<<8 | 4) << 8) | projectQuota
	projectEnforced = 1 << 5
	inodeHardLimit  = 1 << 1
	blockHardLimit  = 1 << 3
	projectInherit  = 0x00000200
)

type diskQuota struct {
	Version                                          uint8
	Flags                                            uint8
	Fields                                           uint16
	ID                                               uint32
	Hard, Soft, InodeHard, InodeSoft, Blocks, Inodes uint64
	Rest                                             [56]byte
}

type attributes struct {
	Flags, ExtentSize, Extents, Project, CowExtentSize uint32
	Padding                                            [8]byte
}

func quota(fd int, command, id uintptr, data unsafe.Pointer) error {
	_, _, errno := unix.Syscall6(unix.SYS_QUOTACTL_FD, uintptr(fd), command, id, uintptr(data), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func ioctl(fd int, request uintptr, a *attributes) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), request, uintptr(unsafe.Pointer(a)))
	if errno != 0 {
		return errno
	}
	return nil
}

func supported(f *os.File) error {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &fs); err != nil {
		return err
	}
	if fs.Type != unix.XFS_SUPER_MAGIC {
		return errors.New("disk_gib requires a local XFS data directory mounted with prjquota")
	}
	var status struct {
		Version, Pad byte
		Flags        uint16
		Rest         [156]byte
	}
	status.Version = 1
	if err := quota(int(f.Fd()), getStatus, 0, unsafe.Pointer(&status)); err != nil {
		return fmt.Errorf("query XFS quota enforcement: %w", err)
	}
	if status.Flags&projectEnforced == 0 {
		return errors.New("XFS project quota enforcement is disabled")
	}
	return nil
}

// Assign sets inheritance and the limit on a newly created, empty directory.
// All allocators sharing a device serialize ID selection with a private host lock.
func Assign(dir string, gib int) error {
	if gib < 1 || gib > 1024 {
		return errors.New("disk_gib must be between 1 and 1024")
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = supported(f); err != nil {
		return err
	}
	var st unix.Stat_t
	fd := int(f.Fd())
	if err = unix.Fstat(fd, &st); err != nil {
		return err
	}
	lock, err := quotaLock(st.Dev)
	if err != nil {
		return err
	}
	defer lock.Close()
	var a attributes
	if err = ioctl(fd, fsGetXAttr, &a); err != nil {
		return err
	}
	id := max(uint32(st.Ino), 1)
	start := id
	for {
		var old diskQuota
		err = quota(fd, getQuota, uintptr(id), unsafe.Pointer(&old))
		if errors.Is(err, unix.ENOENT) {
			break
		}
		if err != nil {
			return err
		}
		if old.Hard == 0 && old.Soft == 0 && old.InodeHard == 0 && old.InodeSoft == 0 && old.Blocks == 0 && old.Inodes == 0 {
			break
		}
		id = max(id+1, 1)
		if id == start {
			return errors.New("XFS project IDs exhausted")
		}
	}
	if err := setLimit(fd, id, gib); err != nil {
		return err
	}
	a.Project = id
	a.Flags |= projectInherit
	if err = ioctl(fd, fsSetXAttr, &a); err != nil {
		return errors.Join(err, setLimit(fd, id, 0))
	}
	return nil
}

func quotaLock(dev uint64) (*os.File, error) {
	return storage.Lock(filepath.Join("/run/basalt-quota", fmt.Sprintf("%x.lock", dev)), false, 0700)
}

func setLimit(fd int, id uint32, gib int) error {
	d := diskQuota{Version: 1, Flags: 2, Fields: blockHardLimit | inodeHardLimit, ID: id, InodeHard: uint64(gib) * 65536, Hard: uint64(gib) << 21}
	return quota(fd, setQuota, uintptr(id), unsafe.Pointer(&d))
}

func Supported(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	// The worker configures each project using initial-namespace CAP_SYS_ADMIN.
	var h = unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	return supported(f) == nil && unix.Capget(&h, &data[0]) == nil && data[0].Effective&(1<<unix.CAP_SYS_ADMIN) != 0
}

// Remove serializes teardown with allocation, retaining the project ID until a failed quota reset can be retried.
func Remove(dir string, remove func() error) error {
	dir = filepath.Clean(dir)
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_DIRECTORY, 0)
	if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		if st, e := os.Lstat(dir); e == nil && st.Mode()&os.ModeSymlink != 0 {
			return remove()
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return remove()
	}
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), dir)
	var lock *os.File
	defer func() {
		f.Close()
		if lock != nil {
			lock.Close()
		}
	}()
	var fs unix.Statfs_t
	if err = unix.Fstatfs(int(f.Fd()), &fs); err != nil {
		return err
	}
	if fs.Type != unix.XFS_SUPER_MAGIC {
		return remove()
	}
	var st unix.Stat_t
	if err = unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	lock, err = quotaLock(st.Dev)
	if err != nil {
		return err
	}
	var a attributes
	if err = ioctl(int(f.Fd()), fsGetXAttr, &a); err != nil {
		return err
	}
	if a.Project == 0 || a.Flags&projectInherit == 0 {
		return remove()
	}
	// Removing an ordinary child of another project must preserve the ancestor's limits.
	parentfd, err := unix.Openat(fd, "..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	parent := os.NewFile(uintptr(parentfd), "quota parent")
	defer parent.Close()
	var parentStat unix.Stat_t
	if err := unix.Fstat(int(parent.Fd()), &parentStat); err != nil {
		return err
	}
	if parentStat.Dev == st.Dev {
		var inherited attributes
		if err := ioctl(int(parent.Fd()), fsGetXAttr, &inherited); err != nil {
			return err
		}
		if a.Project == inherited.Project {
			return remove()
		}
	}

	// Keep the charged inode discoverable until its limit can be reset successfully.

	var prior diskQuota
	if err := quota(fd, getQuota, uintptr(a.Project), unsafe.Pointer(&prior)); err != nil {
		return err
	}
	if err := setLimit(fd, a.Project, 0); err != nil {
		return err
	}
	if err := remove(); err != nil {
		if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
			prior.Fields = blockHardLimit | inodeHardLimit
			return errors.Join(err, quota(fd, setQuota, uintptr(a.Project), unsafe.Pointer(&prior)))
		}
		return err
	}
	return nil
}
