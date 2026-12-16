package image

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/storage"
	"golang.org/x/sys/unix"
)

// Import extracts a rootfs tar (optionally gzip-compressed) as a single
// content-addressed layer and writes a basalt manifest for name:tag.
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

// StoreLayer publishes a freshly imported tar under its uncompressed digest.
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
	present, err := s.HasLayer(id)
	if err != nil || present {
		return err
	}
	_, err = s.extractLayer(id, stream)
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
	hash := sha256.New()
	members := map[string]Member{}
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
	present, err := s.HasLayer(id)
	if err != nil || present {
		return id, err
	}
	if err = os.Rename(tmp, s.LayerPath(id)); err != nil {
		// A concurrent pull may have published the same verified layer first.
		if present, check := s.HasLayer(id); check == nil && present {
			return id, nil
		}
		return "", fmt.Errorf("finalize layer: %w", err)
	}
	return id, nil
}

// ExtractTar unpacks a tar stream into dest, rejecting any entry that would
// escape dest lexically or by following an existing symlinked parent.
// Character/block devices and FIFOs are skipped.
func ExtractTar(r io.Reader, dest string) error {
	return extractTar(r, dest, nil)
}

func extractTar(r io.Reader, dest string, members map[string]Member) error {
	maxBytes, err := storage.ByteLimit("BASALT_IMAGE_LAYER_MAX_BYTES", 4<<30)
	if err != nil {
		return err
	}
	maxEntries := 250_000
	const entryLimitEnv = "BASALT_IMAGE_LAYER_MAX_ENTRIES"
	if value := os.Getenv(entryLimitEnv); value != "" {
		maxEntries, err = strconv.Atoi(value)
		if err != nil || maxEntries <= 0 {
			return fmt.Errorf("%s must be a positive integer", entryLimitEnv)
		}
	}

	r = filetree.LimitArchiveReader(r, maxBytes)
	err = unpackLayerEntries(tar.NewReader(r), dest, members, maxBytes, maxEntries)
	if err == nil && members != nil {
		// Stored layers hash the complete uncompressed stream, including trailing padding.
		_, err = io.Copy(io.Discard, r)
	}
	if errors.Is(err, filetree.ErrArchiveLimit) {
		return fmt.Errorf("image layer exceeds %d uncompressed bytes", maxBytes)
	}
	return err
}

func unpackLayerEntries(tr *tar.Reader, dest string, members map[string]Member, maxBytes int64, maxEntries int) error {
	cleanDest := filepath.Clean(dest)
	paths := make(map[string]bool)
	var logicalBytes int64
	for entries := 0; ; entries++ {
		hdr, err := tr.Next()
		if err == io.EOF {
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
		target := filepath.Join(dest, name)
		if target != cleanDest && !strings.HasPrefix(target, cleanDest+string(os.PathSeparator)) {
			return fmt.Errorf("illegal path in tar: %q", hdr.Name)
		}
		if err := ensureNoSymlinkInParents(cleanDest, target); err != nil {
			return err
		}

		if members != nil {
			members[name] = Member{DevMajor: hdr.Devmajor, DevMinor: hdr.Devminor, Xattrs: hdr.Xattrs, Mode: hdr.Mode, UID: hdr.Uid, GID: hdr.Gid, Type: hdr.Typeflag, Link: hdr.Linkname, ModTime: hdr.ModTime, Size: hdr.Size}
		}
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeSymlink, tar.TypeLink, tar.TypeReg, tar.TypeRegA:
		default:
			continue // Special files have metadata but create no paths.
		}
		if len(name) >= unix.PathMax {
			return fmt.Errorf("image layer member name: %w", unix.ENAMETOOLONG)
		}
		// MkdirAll may create parents that have no header of their own.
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
			if info, e := os.Lstat(target); e == nil && !info.IsDir() {
				return fmt.Errorf("expected directory %q", hdr.Name)
			}
			if err := os.MkdirAll(target, mode); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			// Sparse members can expand beyond the size of the tar stream.
			if hdr.Size > maxBytes-logicalBytes {
				return fmt.Errorf("image layer exceeds %d logical file bytes", maxBytes)
			}
			logicalBytes += hdr.Size
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			if info, e := os.Lstat(target); e == nil && !info.Mode().IsRegular() {
				return fmt.Errorf("expected regular file %q", hdr.Name)
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|unix.O_NOFOLLOW, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err = out.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			if !filepath.IsLocal(hdr.Linkname) {
				return fmt.Errorf("invalid hard link %q", hdr.Linkname)
			}
			linkTarget := filepath.Join(dest, hdr.Linkname)
			if linkTarget != cleanDest && !strings.HasPrefix(linkTarget, cleanDest+string(os.PathSeparator)) {
				return fmt.Errorf("illegal hardlink target in tar: %q", hdr.Linkname)
			}
			if err := ensureNoSymlinkInParents(cleanDest, linkTarget); err != nil {
				return err
			}
			info, err := os.Lstat(linkTarget)
			if members != nil && os.IsNotExist(err) {
				continue
			} // A hardlink may refer to another layer.
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("expected regular hard link source %q", hdr.Linkname)
			}
			os.Remove(target)
			if err := os.Link(linkTarget, target); err != nil {
				return err
			}
		}
	}
}

// ensureNoSymlinkInParents verifies that no existing path segment between dest
// and target is a symlink, preventing extraction from following a malicious
// symlink out of dest. dest must be the cleaned destination root.
func ensureNoSymlinkInParents(dest, target string) error {
	rel, err := filepath.Rel(dest, target)
	if err != nil {
		return err
	}
	cur := dest
	parts := strings.Split(filepath.Dir(rel), string(os.PathSeparator))
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		cur = filepath.Join(cur, p)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to extract through symlinked parent %q", cur)
		}
	}
	return nil
}
