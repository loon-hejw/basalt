package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/filetree"
	taskid "github.com/hejw/basalt/internal/core/id"
)

type View interface {
	Export(context.Context, *os.File) (string, error)
	Install(context.Context, *os.File, string) error
}

type Slot string

func (s Slot) Work() string { return filepath.Join(string(s), "workspace") }

func (s Slot) Base() (string, error) {
	b, err := os.ReadFile(filepath.Join(string(s), "base"))
	if err != nil {
		return "", err
	}
	if len(b) != 0 && !taskid.Valid(string(b)) {
		return "", errors.New("invalid working copy revision")
	}
	return string(b), nil
}

func (s Slot) Adopt(work string) error {
	if err := os.MkdirAll(string(s), 0711); err != nil {
		return err
	}
	if _, err := os.Lstat(s.Work()); errors.Is(err, os.ErrNotExist) {
		if err = os.Rename(work, s.Work()); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	target, err := filepath.Rel(filepath.Dir(work), s.Work())
	if err != nil {
		return err
	}
	if old, e := os.Readlink(work); e == nil && old == target {
		return nil
	}
	return os.Symlink(target, work)
}

func (s Slot) Export(_ context.Context, f *os.File) (string, error) {
	b, err := s.Base()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return b, filetree.PackLimited(f, s.Work(), FilesFormat, Private, filetree.DefaultArchiveBytes)
}

func (s Slot) Install(_ context.Context, f *os.File, base string) error {
	return s.Replace(base, func(dir string) error { return Stage(f, s.Work(), dir) })
}

func (s Slot) Replace(base string, populate func(string) error) error {
	if base != "" && !taskid.Valid(base) {
		return errors.New("invalid project revision")
	}
	tmp, err := os.MkdirTemp(filepath.Dir(string(s)), ".project-view-")
	if err != nil {
		return err
	}
	defer filetree.RemoveTree(tmp)
	work := filepath.Join(tmp, "workspace")
	if err = errors.Join(os.Chmod(tmp, 0711), os.Mkdir(work, 0700)); err != nil {
		return err
	}
	if err = populate(work); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(tmp, "base"), []byte(base), 0600); err != nil {
		return err
	}
	return filetree.ExchangeDirs(tmp, string(s))
}

type Directory string

func (d Directory) Export(_ context.Context, out *os.File) (string, error) {
	return "", filetree.PackLimited(out, string(d), FilesFormat, Private, filetree.DefaultArchiveBytes)
}

func (d Directory) Install(_ context.Context, in *os.File, _ string) error {
	tmp, err := os.MkdirTemp(filepath.Dir(string(d)), ".merge-")
	if err != nil {
		return err
	}
	defer filetree.RemoveTree(tmp)
	if err = Stage(in, string(d), tmp); err != nil {
		return err
	}
	return filetree.ExchangeDirs(tmp, string(d))
}

func Stage(data io.Reader, live, dest string) error {
	err := filepath.WalkDir(live, func(src string, d fs.DirEntry, err error) error {
		if err != nil || src == live || !Private(d.Name()) {
			return err
		}
		rel, err := filepath.Rel(live, src)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		if err = linkPrivate(src, target, d); err != nil {
			return fmt.Errorf("preserve %s: %w", rel, err)
		}
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return err
	}
	return filetree.UnpackLimited(data, dest, FilesFormat, filetree.DefaultArchiveBytes)
}

func linkPrivate(src, dst string, d fs.DirEntry) error {
	if d.Type()&fs.ModeSymlink != 0 {
		link, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(link, dst)
	}
	if !d.IsDir() {
		return os.Link(src, dst)
	}
	info, err := d.Info()
	if err != nil {
		return err
	}
	if err = os.Mkdir(dst, 0700); err != nil {
		return err
	}
	children, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, child := range children {
		if err = linkPrivate(filepath.Join(src, child.Name()), filepath.Join(dst, child.Name()), child); err != nil {
			return err
		}
	}
	return os.Chmod(dst, info.Mode().Perm())
}
