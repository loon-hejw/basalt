package image

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/storage"
)

// ImageManifest is basalt's own per-image record (not an OCI manifest).
// Layers are diffIDs ordered bottom (base) to top.
type ImageManifest struct {
	RawConfig      json.RawMessage `json:"oci_config,omitempty"`
	ManifestDigest string          `json:"manifest_digest,omitempty"`
	Name           string          `json:"name"`
	Tag            string          `json:"tag"`
	Digest         string          `json:"digest,omitempty"`
	Registry       string          `json:"registry"`
	Platform       string          `json:"platform"`
	Env            []string        `json:"env,omitempty"`
	Entrypoint     []string        `json:"entrypoint,omitempty"`
	Cmd            []string        `json:"cmd,omitempty"`
	WorkingDir     string          `json:"working_dir,omitempty"`
	Layers         []string        `json:"layers"`
	PulledAt       time.Time       `json:"pulled_at"`
}

func (m ImageManifest) reference() (Reference, error) {
	if m.Digest != "" {
		return ParseReference(m.Name + "@" + m.Digest)
	}
	return ParseReference(m.Name + ":" + m.Tag)
}

func (s *Store) WriteImageManifest(m ImageManifest) error {
	r, err := m.reference()
	if err != nil {
		return err
	}
	if m.Name != r.Repository || m.Tag != r.Tag {
		return fmt.Errorf("invalid manifest reference %q", r)
	}
	return storage.WriteJSON(s.ImageManifestPath(m.Name, r.key()), m, 0755, 0644)
}

func (s *Store) ReadImageManifest(name, tag string) (ImageManifest, error) {
	r, err := ParseReference(name + ":" + tag)
	if err != nil {
		return ImageManifest{}, err
	}
	return s.Lookup(r)
}

func (s *Store) Lookup(r Reference) (ImageManifest, error) {
	var m ImageManifest
	path := s.ImageManifestPath(r.Repository, r.key())
	err := storage.ReadJSON(path, &m)
	if err == nil {
		found, e := m.reference()
		if e != nil || found != r {
			return m, fmt.Errorf("manifest reference mismatch at %s", path)
		}
		return m, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return m, err
	}
	// Older versions split registry ports and digests at the last colon.
	if r.Digest != "" || strings.Contains(r.Repository, ":") {
		found := false
		err = s.walkImages(func(_ string, other ImageManifest) error {
			ref, e := other.reference()
			if e == nil && ref == r {
				m = other
				m.Name, m.Tag, m.Digest = r.Repository, r.Tag, r.Digest
				found = true
			}
			return nil
		})
		if err != nil || found {
			return m, err
		}
	}
	return m, fmt.Errorf("image %s: %w", r, fs.ErrNotExist)
}

func (s *Store) walkImages(visit func(string, ImageManifest) error) error {
	root := filepath.Join(s.Root, "images")
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() != "manifest.json" {
			return nil
		}
		var m ImageManifest
		if err := storage.ReadJSON(path, &m); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		return visit(path, m)
	})
}

func (s *Store) ListImages() ([]ImageManifest, error) {
	var out []ImageManifest
	index := map[Reference]int{}
	err := s.walkImages(func(path string, m ImageManifest) error {
		r, err := m.reference()
		if err != nil {
			return err
		}
		m.Name, m.Tag, m.Digest = r.Repository, r.Tag, r.Digest
		if i, ok := index[r]; ok {
			if path == s.ImageManifestPath(r.Repository, r.key()) {
				out[i] = m
			}
		} else {
			index[r] = len(out)
			out = append(out, m)
		}
		return nil
	})
	return out, err
}

func (s *Store) RemoveImage(name, tag string) error {
	r, err := ParseReference(name + ":" + tag)
	if err != nil {
		return err
	}
	return s.RemoveReference(r)
}

func (s *Store) RemoveReference(r Reference) error {
	lock, err := s.LockLayers(false)
	if err != nil {
		return err
	}
	defer lock.Close()
	var paths []string
	err = s.walkImages(func(path string, m ImageManifest) error {
		if ref, e := m.reference(); e == nil && ref == r {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return fmt.Errorf("image %s: %w", r, fs.ErrNotExist)
	}
	for _, path := range paths {
		if err := os.Remove(path); err != nil {
			return err
		}
		_ = os.Remove(filepath.Dir(path)) // A nested repository may still use this directory.
	}
	return nil
}

// PruneLayers deletes content-addressed layer directories under
// layers/sha256 that are not referenced by any image manifest. It returns the
// diffID hexes removed and the total bytes reclaimed. A missing layers dir is
// not an error.
func (s *Store) PruneLayers() (removed []string, freed int64, err error) {
	lock, err := s.LockLayers(false)
	if err != nil {
		return nil, 0, err
	}
	defer lock.Close()
	inUse := map[string]bool{}
	views := map[string]bool{}
	err = s.walkImages(func(_ string, m ImageManifest) error {
		key, err := viewKey(m)
		if err != nil {
			return err
		}
		views[key] = true
		for _, diffID := range m.Layers {
			inUse[layerHex(diffID)] = true
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}

	pinned, err := s.pinnedRoots(inUse)
	if err != nil {
		return nil, 0, err
	}
	layersDir := filepath.Join(s.Root, "layers", "sha256")
	entries, rerr := os.ReadDir(layersDir)
	if rerr != nil && !os.IsNotExist(rerr) {
		return nil, 0, rerr
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || inUse[e.Name()] {
			continue
		}
		dir := filepath.Join(layersDir, e.Name())
		size, derr := removeImageEntry(dir)
		if derr != nil {
			return removed, freed, derr
		}
		if e := os.Remove(s.memberPath(e.Name())); e != nil && !errors.Is(e, os.ErrNotExist) {
			return removed, freed, e
		}
		removed = append(removed, e.Name())
		freed += size
	}
	nativeDir := filepath.Join(s.Root, "layers", "overlay-v1")
	native, err := os.ReadDir(nativeDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, freed, err
	}
	for _, e := range native {
		if !e.IsDir() || !digestPattern.MatchString("sha256:"+e.Name()) || inUse[e.Name()] {
			continue
		}
		n, err := removeImageEntry(filepath.Join(nativeDir, e.Name()))
		if err != nil {
			return removed, freed, err
		}
		freed += n
	}
	for key := range views {
		pinned[key] = true
	}
	for _, dir := range []string{"rootfs-cache", "vm-images"} {
		live := views
		if dir == "rootfs-cache" {
			live = pinned
		}
		items, n, e := s.pruneCache(dir, live)
		removed = append(removed, items...)
		freed += n
		if e != nil {
			return removed, freed, e
		}
	}
	return removed, freed, nil
}

// layerHex strips a leading "sha256:" (or any "alg:") prefix from a diffID.
func layerHex(diffID string) string {
	if i := strings.Index(diffID, ":"); i >= 0 {
		return diffID[i+1:]
	}
	return diffID
}

// The caller holds the exclusive layers lock and has verified the entry is unused.
func removeImageEntry(dir string) (int64, error) {
	var total int64
	// The native layer and portable payload can share data, as can entries
	// within a layer. Count an inode when this removal unlinks its last name.
	links := map[[2]uint64]uint64{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// Old layers and rootfs views may contain directories with mode 0000.
			return os.Chmod(path, 0700)
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		st := info.Sys().(*syscall.Stat_t)
		if st.Nlink > 1 {
			key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
			links[key]++
			if links[key] < uint64(st.Nlink) {
				return nil
			}
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, filetree.RemoveTree(dir)
}
