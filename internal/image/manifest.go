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
		if found, e := m.reference(); e != nil || found != r {
			return m, fmt.Errorf("manifest reference mismatch at %s", path)
		}
		return m, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return m, err
	}
	if r.Digest != "" || strings.Contains(r.Repository, ":") {
		found := false
		err = s.walkImages(func(_ string, other ImageManifest) error {
			if ref, e := other.reference(); e == nil && ref == r {
				m = other
				m.Name, m.Tag, m.Digest, found = r.Repository, r.Tag, r.Digest, true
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
	return filepath.WalkDir(filepath.Join(s.Root, "images"), func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || d.IsDir() || d.Name() != "manifest.json" {
			return err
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
		_ = os.Remove(filepath.Dir(path))
	}
	return nil
}

func (s *Store) PruneLayers() (removed []string, freed int64, err error) {
	lock, err := s.LockLayers(false)
	if err != nil {
		return nil, 0, err
	}
	defer lock.Close()
	inUse, views := map[string]bool{}, map[string]bool{}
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
		size, derr := removeImageEntry(filepath.Join(layersDir, e.Name()))
		if derr != nil {
			return removed, freed, derr
		}
		if e := os.Remove(s.memberPath(e.Name())); e != nil && !errors.Is(e, os.ErrNotExist) {
			return removed, freed, e
		}
		removed, freed = append(removed, e.Name()), freed+size
	}
	nativeDir := filepath.Join(s.Root, "layers", "overlay-v1")
	native, err := os.ReadDir(nativeDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, freed, err
	}
	for _, e := range native {
		if !e.IsDir() || !filetree.DigestValid(e.Name()) || inUse[e.Name()] {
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
		removed, freed = append(removed, items...), freed+n
		if e != nil {
			return removed, freed, e
		}
	}
	return removed, freed, nil
}

func layerHex(diffID string) string {
	if _, hex, ok := strings.Cut(diffID, ":"); ok {
		return hex
	}
	return diffID
}

func removeImageEntry(dir string) (int64, error) {
	var total int64
	links := map[[2]uint64]uint64{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(path, 0700)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if st := info.Sys().(*syscall.Stat_t); st.Nlink > 1 {
			key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
			if links[key]++; links[key] < uint64(st.Nlink) {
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
