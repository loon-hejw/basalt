package filetree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
)

// CloneTree makes a separately writable tree and preserves symbolic links as links.
func CloneTree(ctx context.Context, src, dst string) error {
	var dirs []dirMeta
	type inode struct{ device, number uint64 }
	links := make(map[inode]string)
	err := filepath.WalkDir(src, func(from string, entry fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		rel, err := filepath.Rel(src, from)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			if err = os.Mkdir(to, 0700); err != nil {
				return err
			}
			dirs = append(dirs, dirMeta{to, info.Mode().Perm(), info.ModTime()})
			return nil
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(from)
			if err != nil {
				return err
			}
			return os.Symlink(target, to)
		case info.Mode().IsRegular():
			if st := info.Sys().(*syscall.Stat_t); st.Nlink > 1 {
				key := inode{uint64(st.Dev), uint64(st.Ino)}
				if copied, ok := links[key]; ok {
					return os.Link(copied, to)
				}
				links[key] = to
			}
			return CloneFile(from, to)
		default:
			return fmt.Errorf("cannot fork special file %s", rel)
		}
	})
	if err != nil {
		return err
	}
	for _, d := range slices.Backward(dirs) {
		if err = errors.Join(os.Chtimes(d.name, d.mtime, d.mtime), os.Chmod(d.name, d.mode)); err != nil {
			return err
		}
	}
	return nil
}

func CloneFile(from, to string) error {
	if ok, err := cloneFile(from, to); ok || err != nil {
		return err
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	return errors.Join(os.Chmod(to, info.Mode().Perm()), os.Chtimes(to, info.ModTime(), info.ModTime()))
}

// Installed packages can leave read-only directories in a workspace.
func RemoveTree(dir string) error {
	if err := os.RemoveAll(dir); !errors.Is(err, fs.ErrPermission) {
		return err
	}
	if err := filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		return os.Chmod(name, 0700)
	}); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}
