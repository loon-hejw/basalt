package image

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/hejw/basalt/internal/core/storage"
)

// BindRoot records the task metadata that owns a lower directory. The caller holds
// the shared layers lock until the metadata is committed or creation rolls back.
func (s *Store) BindRoot(taskFile string) error {
	name := fmt.Sprintf("%x", sha256.Sum256([]byte(taskFile)))
	return storage.WriteJSON(filepath.Join(s.Root, "image-pins", name), taskFile, 0700, 0600)
}

func (s *Store) pinnedRoots(layers map[string]bool) (map[string]bool, error) {
	roots := map[string]bool{}
	dir := filepath.Join(s.Root, "image-pins")
	pins, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, pin := range pins {
		if strings.HasPrefix(pin.Name(), ".") || pin.IsDir() {
			continue
		}
		var path string
		name := filepath.Join(dir, pin.Name())
		if err := storage.ReadJSON(name, &path); err != nil {
			return nil, err
		}
		type imageRef struct {
			Root   string   `json:"image_root"`
			Layers []string `json:"image_layers"`
		}
		var task struct {
			imageRef
			Workload imageRef `json:"workload"`
		}
		err := storage.ReadJSON(path, &task)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		ref := task.imageRef
		if ref.Root == "" && len(ref.Layers) == 0 {
			ref = task.Workload
		}
		if err != nil || ref.Root == "" && len(ref.Layers) == 0 {
			if err := os.Remove(name); err != nil {
				return nil, err
			}
			continue
		}
		if ref.Root != "" {
			roots[filepath.Base(ref.Root)] = true
		}
		for _, lower := range ref.Layers {
			hex := filepath.Base(lower)
			if !digestPattern.MatchString("sha256:"+hex) || lower != s.nativePath(hex) {
				return nil, fmt.Errorf("invalid pinned image layer %q", lower)
			}
			layers[hex] = true
		}
	}
	return roots, nil
}

func (s *Store) pruneCache(directory string, live map[string]bool) ([]string, int64, error) {
	base := filepath.Join(s.Root, directory)
	files, err := os.ReadDir(base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var removed []string
	var freed int64
	for _, f := range files {
		name := f.Name()
		key, _, _ := strings.Cut(name, ".")
		if !digestPattern.MatchString("sha256:"+key) || live[key] {
			continue
		}
		path := filepath.Join(base, name)
		if strings.HasSuffix(name, ".lock") {
			if err = os.Remove(path); err != nil {
				return removed, freed, err
			}
			continue
		}
		if directory == "rootfs-cache" {
			if !f.IsDir() {
				continue
			}
		} else if !strings.HasSuffix(name, ".ext4") {
			continue
		}
		size, err := removeImageEntry(path)
		if err != nil {
			return removed, freed, err
		}
		removed = append(removed, filepath.Join(directory, name))
		freed += size
	}
	return removed, freed, nil
}
