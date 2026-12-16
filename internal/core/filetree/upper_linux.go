package filetree

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/hejw/basalt/internal/core/userns"
	"golang.org/x/sys/unix"
)

func privateXattr(key string) bool {
	if strings.HasPrefix(key, "user.overlay.") {
		// Attributes used by the mounted overlay (userxattr, index=off, metacopy=off).
		return key == "user.overlay.opaque" || key == "user.overlay.whiteout"
	}
	return strings.HasPrefix(key, "user.")
}

func setUpperHeader(path string, h *tar.Header) error {
	var err error
	h.Uid, err = userns.ImageOwner(h.Uid, os.Geteuid())
	if err != nil {
		return err
	}
	h.Gid, err = userns.ImageOwner(h.Gid, os.Getegid())
	if err != nil {
		return err
	}
	h.Uname, h.Gname = "", ""
	if h.Typeflag == tar.TypeChar && (h.Devmajor != 0 || h.Devminor != 0) {
		return errors.New("private image contains a device other than a whiteout")
	}
	if h.Typeflag == tar.TypeSymlink {
		return nil
	}
	n, err := unix.Llistxattr(path, nil)
	if errors.Is(err, unix.EOPNOTSUPP) || n == 0 && err == nil {
		return nil
	}
	if err != nil {
		return err
	}
	names := make([]byte, n)
	n, err = unix.Llistxattr(path, names)
	if err != nil {
		return err
	}
	for raw := range bytes.SplitSeq(names[:n], []byte{0}) {
		key := string(raw)
		if !privateXattr(key) {
			continue
		}
		n, err := unix.Lgetxattr(path, key, nil)
		if err != nil {
			return err
		}
		v := make([]byte, n)
		if _, err = unix.Lgetxattr(path, key, v); err != nil {
			return err
		}
		if h.Xattrs == nil {
			h.Xattrs = map[string]string{}
		}
		h.Xattrs[key] = string(v)
	}
	return nil
}

func upperInode(st os.FileInfo) string {
	info := st.Sys().(*syscall.Stat_t)
	if !st.Mode().IsRegular() || info.Nlink <= 1 {
		return ""
	}
	return fmt.Sprintf("%d/%d", info.Dev, info.Ino)
}

func restoreUpperHeader(path string, h *tar.Header) error {
	if os.Geteuid() == 0 {
		uid, err := userns.HostOwner(h.Uid, os.Geteuid())
		if err != nil {
			return err
		}
		gid, err := userns.HostOwner(h.Gid, os.Getegid())
		if err != nil {
			return err
		}
		if err = os.Lchown(path, uid, gid); err != nil {
			return err
		}
	}
	if h.Typeflag == tar.TypeSymlink {
		return nil
	}
	for key, v := range h.Xattrs {
		if privateXattr(key) {
			if err := unix.Lsetxattr(path, key, []byte(v), 0); err != nil {
				return err
			}
		}
	}
	return nil
}

func makeWhiteout(path string) error {
	// RENAME_WHITEOUT also works when mknod is unavailable to a rootless worker.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	f.Close()
	next, err := os.CreateTemp(filepath.Dir(path), ".whiteout-")
	if err != nil {
		return err
	}
	next.Close()
	defer os.Remove(next.Name())
	return unix.Renameat2(unix.AT_FDCWD, path, unix.AT_FDCWD, next.Name(), unix.RENAME_WHITEOUT)
}
