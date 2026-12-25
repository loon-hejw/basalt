package image

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/userns"
	"golang.org/x/sys/unix"
)

func (s *Store) prepareNativeLayer(id, source string, members map[string]Member) error {
	dest := s.nativePath(id)
	if st, err := os.Stat(dest); err == nil && st.IsDir() {
		return nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	v := &View{Files: map[string]Member{}}
	if err := v.applyLayer(source, members); err != nil {
		return nil
	}
	var markers []string
	for name := range members {
		target, ok := strings.CutPrefix(filepath.Base(name), ".wh.")
		if !ok {
			continue
		}
		if target == "" || target == "." || target == ".." {
			return nil
		}
		if resolved, err := v.imagePath(name); err != nil || resolved != name {
			return nil
		}
		for dir := filepath.Dir(name); dir != "."; dir = filepath.Dir(dir) {
			if _, exists := v.Files[dir]; exists {
				break
			}
			v.Files[dir] = Member{Type: tar.TypeDir, Mode: 0755}
		}
		markers = append(markers, name)
	}
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(dir, ".build-")
	if err != nil {
		return err
	}
	defer filetree.RemoveTree(tmp)
	var unsupportedMarker bool
	err = v.writeTree(context.Background(), tmp, nil, nil, nativePayload, func() error {
		for _, name := range markers {
			parent, base := filepath.Dir(name), filepath.Base(name)
			target := filepath.Join(parent, strings.TrimPrefix(base, ".wh."))
			var err error
			switch {
			case base == ".wh..wh..opq":
				err = setOpaque(filepath.Join(tmp, parent))
			case v.Files[target].Type == tar.TypeDir:
				err = setOpaque(filepath.Join(tmp, target))
			case v.Files[target].Type == 0:
				err = unix.Mknod(filepath.Join(tmp, target), unix.S_IFCHR|0600, 0)
			}
			if err != nil {
				unsupportedMarker = UnsupportedOverlay(err)
				return err
			}
		}
		return nil
	})
	if err != nil {
		if unsupportedMarker {
			return nil
		}
		return err
	}
	if err = os.Rename(tmp, dest); errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
		if st, check := os.Stat(dest); check == nil && st.IsDir() {
			return nil
		}
	}
	return err
}

func setOpaque(path string) error {
	if os.Geteuid() == 0 {
		if err := unix.Setxattr(path, "trusted.overlay.opaque", []byte("y"), 0); err != nil {
			return err
		}
	}
	return unix.Setxattr(path, "user.overlay.opaque", []byte("y"), 0)
}

func nativePayload(e Member, target string) error {
	st, err := os.Lstat(e.Source)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("invalid OCI layer payload %s", e.Source)
	}
	stat := st.Sys().(*syscall.Stat_t)
	sameOwners := os.Geteuid() != 0 || int(stat.Uid) == e.UID && int(stat.Gid) == e.GID
	if stat.Nlink == 1 && sameOwners && int64(stat.Mode&07777) == e.Mode&01777 {
		if err := os.Link(e.Source, target); err == nil {
			return nil
		} else if !errors.Is(err, unix.EXDEV) && !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.EMLINK) {
			return err
		}
	}
	return copyRegular(e, target)
}

func UnsupportedOverlay(err error) bool {
	return errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENODEV) || errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.E2BIG) || errors.Is(err, unix.ELOOP)
}

func (s *Store) NativeLowers(v *View, mapped bool) ([]string, error) {
	if !v.direct {
		return nil, nil
	}
	if mapped {
		for _, e := range v.Files {
			if e.UID < 0 || e.GID < 0 || e.UID >= userns.ImageCount || e.GID >= userns.ImageCount {
				return nil, fmt.Errorf("unmapped OCI owner %d:%d", e.UID, e.GID)
			}
		}
	}
	var lowers []string
	for _, diffID := range v.Manifest.Layers {
		path := s.nativePath(diffID)
		st, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !st.IsDir() {
			return nil, fmt.Errorf("invalid native layer %s", path)
		}
		if st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			return nil, nil
		}
		lowers = append(lowers, path)
	}
	slices.Reverse(lowers)
	return lowers, nil
}

func (s *Store) sandboxLowers(ctx context.Context, v *View, writable bool) ([]string, error) {
	lowers, err := s.NativeLowers(v, writable && os.Geteuid() == 0)
	if err != nil || len(lowers) == 0 {
		return nil, err
	}
	if ok, err := s.probeSandboxLowers(ctx, lowers, writable); err != nil || !ok {
		return nil, err
	}
	return lowers, nil
}
