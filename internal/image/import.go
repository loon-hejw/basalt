package image

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/storage"
	"golang.org/x/sys/unix"
)

func (s *Store) Import(tarPath, name, tag string) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return fmt.Errorf("open tar: %w", err)
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(tarPath, ".gz") || strings.HasSuffix(tarPath, ".tgz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return fmt.Errorf("gzip reader: %w", err)
		}
		defer gz.Close()
		r = gz
	}
	lock, err := s.LockLayers(true)
	if err != nil {
		return err
	}
	defer lock.Close()
	diffID, err := s.StoreLayer(r)
	if err != nil {
		return fmt.Errorf("store layer: %w", err)
	}
	return s.WriteImageManifest(ImageManifest{
		Name: name, Tag: tag, Registry: "local", Platform: "local",
		Layers: []string{diffID}, PulledAt: time.Now().UTC(),
	})
}

func (s *Store) StoreLayer(stream io.Reader) (string, error) { return s.extractLayer("", stream) }

func (s *Store) HasLayer(id string) (bool, error) {
	info, err := os.Lstat(s.LayerPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err == nil && !info.IsDir() {
		return false, fmt.Errorf("invalid layer directory %s", id)
	}
	return err == nil, err
}

func (s *Store) StoreLayerKnown(id string, stream io.Reader) error {
	if present, err := s.HasLayer(id); err != nil || present {
		return err
	}
	_, err := s.extractLayer(id, stream)
	return err
}

func (s *Store) extractLayer(expected string, stream io.Reader) (string, error) {
	base := filepath.Join(s.Root, "layers", "sha256")
	if err := os.MkdirAll(base, 0755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(base, ".tmp-")
	if err != nil {
		return "", err
	}
	defer filetree.RemoveTree(tmp)
	hash, members := sha256.New(), map[string]Member{}
	if err = extractTar(io.TeeReader(stream, hash), tmp, members); err != nil {
		return "", err
	}
	id := fmt.Sprintf("sha256:%x", hash.Sum(nil))
	if expected != "" && id != expected {
		return "", fmt.Errorf("layer digest %s differs from %s", id, expected)
	}
	if err := s.prepareNativeLayer(id, tmp, members); err != nil {
		return "", fmt.Errorf("prepare native layer: %w", err)
	}
	if err = storage.WriteJSON(s.memberPath(id), members, 0755, 0644); err != nil {
		return "", err
	}
	if present, err := s.HasLayer(id); err != nil || present {
		return id, err
	}
	if err = os.Rename(tmp, s.LayerPath(id)); err != nil {
		if present, check := s.HasLayer(id); check == nil && present {
			return id, nil
		}
		return "", fmt.Errorf("finalize layer: %w", err)
	}
	return id, nil
}

func ExtractTar(r io.Reader, dest string) error { return extractTar(r, dest, nil) }

func extractTar(r io.Reader, dest string, members map[string]Member) error {
	maxBytes, err := storage.ByteLimit("BASALT_IMAGE_LAYER_MAX_BYTES", 4<<30)
	if err != nil {
		return err
	}
	maxEntries := 250_000
	const entryLimitEnv = "BASALT_IMAGE_LAYER_MAX_ENTRIES"
	if value := os.Getenv(entryLimitEnv); value != "" {
		if maxEntries, err = strconv.Atoi(value); err != nil || maxEntries <= 0 {
			return fmt.Errorf("%s must be a positive integer", entryLimitEnv)
		}
	}
	r = filetree.LimitArchiveReader(r, maxBytes)
	err = unpackLayerEntries(tar.NewReader(r), dest, members, maxBytes, maxEntries)
	if err == nil && members != nil {
		_, err = io.Copy(io.Discard, r)
	}
	if errors.Is(err, filetree.ErrArchiveLimit) {
		return fmt.Errorf("image layer exceeds %d uncompressed bytes", maxBytes)
	}
	return err
}

func noSymlinkParent(root *os.Root, name string) error {
	for p := path.Dir(name); p != "."; p = path.Dir(p) {
		fi, err := root.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to extract through symlinked parent %q", p)
		}
	}
	return nil
}

func unpackLayerEntries(tr *tar.Reader, dest string, members map[string]Member, maxBytes int64, maxEntries int) error {
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	paths := map[string]bool{}
	var logicalBytes int64
	for entries := 0; ; entries++ {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if entries >= maxEntries {
			return fmt.Errorf("image layer exceeds %d tar entries", maxEntries)
		}
		if !filepath.IsLocal(hdr.Name) {
			return fmt.Errorf("illegal path in tar: %q", hdr.Name)
		}
		name := filepath.Clean(hdr.Name)
		if err := noSymlinkParent(root, name); err != nil {
			return err
		}
		if members != nil {
			members[name] = Member{DevMajor: hdr.Devmajor, DevMinor: hdr.Devminor, Xattrs: hdr.Xattrs, Mode: hdr.Mode, UID: hdr.Uid, GID: hdr.Gid, Type: hdr.Typeflag, Link: hdr.Linkname, ModTime: hdr.ModTime, Size: hdr.Size}
		}
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeSymlink, tar.TypeLink, tar.TypeReg, tar.TypeRegA:
		default:
			continue
		}
		if len(name) >= unix.PathMax {
			return fmt.Errorf("image layer member name: %w", unix.ENAMETOOLONG)
		}
		for p := name; p != "." && !paths[p]; p = filepath.Dir(p) {
			if len(paths) >= maxEntries {
				return fmt.Errorf("image layer exceeds %d filesystem paths", maxEntries)
			}
			paths[p] = true
		}
		mode := os.FileMode(hdr.Mode).Perm()
		if members != nil {
			if hdr.Typeflag == tar.TypeDir {
				mode |= 0700
			} else {
				mode |= 0600
			}
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if name == "." {
				continue
			}
			if info, e := root.Lstat(name); e == nil && !info.IsDir() {
				return fmt.Errorf("expected directory %q", hdr.Name)
			}
			if err := root.MkdirAll(name, mode); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size > maxBytes-logicalBytes {
				return fmt.Errorf("image layer exceeds %d logical file bytes", maxBytes)
			}
			logicalBytes += hdr.Size
			if err := root.MkdirAll(filepath.Dir(name), 0755); err != nil {
				return err
			}
			if info, e := root.Lstat(name); e == nil && !info.Mode().IsRegular() {
				return fmt.Errorf("expected regular file %q", hdr.Name)
			}
			out, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, tr)
			if err = errors.Join(err, out.Close()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := root.MkdirAll(filepath.Dir(name), 0755); err != nil {
				return err
			}
			_ = root.Remove(name)
			if err := root.Symlink(hdr.Linkname, name); err != nil {
				return err
			}
		case tar.TypeLink:
			if err := root.MkdirAll(filepath.Dir(name), 0755); err != nil {
				return err
			}
			if !filepath.IsLocal(hdr.Linkname) {
				return fmt.Errorf("invalid hard link %q", hdr.Linkname)
			}
			linkTarget := filepath.Clean(hdr.Linkname)
			if err := noSymlinkParent(root, linkTarget); err != nil {
				return err
			}
			info, err := root.Lstat(linkTarget)
			if members != nil && errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("expected regular hard link source %q", hdr.Linkname)
			}
			_ = root.Remove(name)
			if err := root.Link(linkTarget, name); err != nil {
				return err
			}
		}
	}
}
