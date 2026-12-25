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

func ExchangeDirs(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
}

func cloneFile(src, dst string) (bool, error) {
	in, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return false, err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return false, err
	}
	if err = unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil {
		closeErr := errors.Join(out.Close(), os.Remove(dst))
		if errors.Is(err, unix.EXDEV) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EINVAL) {
			return false, closeErr
		}
		return false, errors.Join(err, closeErr)
	}
	if err = errors.Join(out.Chmod(info.Mode().Perm()), out.Close()); err != nil {
		return true, err
	}
	return true, os.Chtimes(dst, info.ModTime(), info.ModTime())
}

func privateXattr(key string) bool {
	if strings.HasPrefix(key, "user.overlay.") {
		return key == "user.overlay.opaque" || key == "user.overlay.whiteout"
	}
	return strings.HasPrefix(key, "user.")
}

func setUpperHeader(path string, h *tar.Header) error {
	var err error
	if h.Uid, err = userns.ImageOwner(h.Uid, os.Geteuid()); err != nil {
		return err
	}
	if h.Gid, err = userns.ImageOwner(h.Gid, os.Getegid()); err != nil {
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
	if n, err = unix.Llistxattr(path, names); err != nil {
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
