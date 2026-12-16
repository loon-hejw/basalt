package image

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/core/storage"
)

func TestCachePruneHonorsManifestAndTaskLifetime(t *testing.T) {
	s := NewStore(t.TempDir())
	var tarball bytes.Buffer
	w := tar.NewWriter(&tarball)
	for _, h := range []tar.Header{{Name: "restricted", Typeflag: tar.TypeDir, Mode: 0}, {Name: "restricted/marker", Typeflag: tar.TypeReg, Mode: 0444}} {
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	id, err := s.StoreLayer(&tarball)
	if err != nil {
		t.Fatal(err)
	}
	m := ImageManifest{Name: "demo", Tag: "v1", Layers: []string{id}}
	if err = s.WriteImageManifest(m); err != nil {
		t.Fatal(err)
	}
	v, err := s.View(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	root, err := s.MaterializeRoot(t.Context(), v)
	if err != nil {
		t.Fatal(err)
	}
	// The metadata may live in an offline bundle outside the registry directory.
	task := filepath.Join(t.TempDir(), "task.json")
	if err = storage.WriteJSON(task, map[string]any{"workload": map[string]string{"image_root": root}}, 0700, 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.BindRoot(task); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(s.Root, "image-pins", ".write-interrupted"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	pinDir := filepath.Join(s.Root, "image-pins", "unrelated-directory")
	if err = os.Mkdir(pinDir, 0700); err != nil {
		t.Fatal(err)
	}
	drive := filepath.Join(s.Root, "vm-images", v.Key+"."+v.Key+".ext4")
	if err = os.Mkdir(filepath.Dir(drive), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(drive, []byte("disk"), 0400); err != nil {
		t.Fatal(err)
	}
	prune := func() {
		t.Helper()
		if _, _, err := s.PruneLayers(); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(p string, want bool) {
		t.Helper()
		_, err := os.Stat(p)
		if want && err != nil || !want && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s present=%v, err=%v", p, want, err)
		}
	}
	prune()
	exists(root, true)
	exists(drive, true)
	if err = s.RemoveImage(m.Name, m.Tag); err != nil {
		t.Fatal(err)
	}
	// Older stores extracted directory permissions directly into the layer.
	if err = os.Chmod(filepath.Join(s.LayerPath(id), "restricted"), 0000); err != nil {
		t.Fatal(err)
	}
	prune()
	exists(s.LayerPath(id), false)
	exists(root, true)
	exists(drive, false)
	if err = os.Remove(task); err != nil {
		t.Fatal(err)
	}
	prune()
	exists(root, false)
	exists(pinDir, true)
	prune()
}
