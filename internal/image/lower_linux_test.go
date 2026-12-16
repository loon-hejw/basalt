package image

import (
	"archive/tar"
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"

	"github.com/hejw/basalt/internal/core/storage"
	"golang.org/x/sys/unix"
)

func TestSingleLayerReimportAndLegacyStore(t *testing.T) {
	s := NewStore(t.TempDir())
	archive := filepath.Join(t.TempDir(), "root.tar")
	writeTestTar(t, archive)
	if err := s.Import(archive, "one", "v1"); err != nil {
		t.Fatal(err)
	}
	m, err := s.ReadImageManifest("one", "v1")
	if err != nil || len(m.Layers) != 1 {
		t.Fatalf("first import: %+v, %v", m, err)
	}
	id := m.Layers[0]
	first, err := os.Stat(s.nativePath(id))
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{"v2", "v1"} {
		if err := s.Import(archive, "one", tag); err != nil {
			t.Fatal(err)
		}
	}
	st, err := os.Stat(s.nativePath(id))
	if err != nil || !os.SameFile(first, st) {
		t.Fatalf("reimport replaced the published native layer: %v", err)
	}
	if err := os.WriteFile(archive, []byte("truncated tar header"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Import(archive, "one", "v1"); err == nil {
		t.Fatal("truncated replacement succeeded")
	}
	for _, tag := range []string{"v1", "v2"} {
		m, err := s.ReadImageManifest("one", tag)
		if err != nil || !reflect.DeepEqual(m.Layers, []string{id}) {
			t.Fatalf("tag %s changed: %+v, %v", tag, m, err)
		}
	}
	// Stores predating both the native tree and the member index can be
	// opened offline, including a stopped sandbox with an image_root pin.
	if err := os.RemoveAll(s.nativePath(id)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.memberPath(id)); err != nil {
		t.Fatal(err)
	}
	v, err := s.View(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	path, layers, err := s.SandboxRoot(t.Context(), v, false)
	if err != nil || len(layers) != 0 {
		t.Fatalf("legacy store: %s, %v, %v", path, layers, err)
	}
	if content, err := os.ReadFile(filepath.Join(path, "bin/hello")); err != nil || len(content) == 0 {
		t.Fatalf("legacy payload: %q, %v", content, err)
	}
}

type layerEntry struct {
	name, value string
	kind        byte
	mode        int64
	uid, gid    int
}

func storeTestLayer(t *testing.T, s *Store, entries ...layerEntry) string {
	t.Helper()
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	for _, entry := range entries {
		h := tar.Header{Name: entry.name, Typeflag: entry.kind, Mode: entry.mode, Uid: entry.uid, Gid: entry.gid}
		switch entry.kind {
		case tar.TypeReg:
			h.Size = int64(len(entry.value))
		case tar.TypeSymlink, tar.TypeLink:
			h.Linkname = entry.value
		}
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Size != 0 {
			if _, err := w.Write([]byte(entry.value)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	id, err := s.StoreLayer(&archive)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestLayerPinsSurviveTagRemoval(t *testing.T) {
	s := NewStore(t.TempDir())
	base := storeTestLayer(t, s, layerEntry{"data", "shared", tar.TypeReg, 0644, 0, 0})
	top := storeTestLayer(t, s, layerEntry{"alias", "data", tar.TypeSymlink, 0777, 0, 0})
	m := ImageManifest{Name: "multi", Tag: "v1", Layers: []string{base, top}}
	if err := s.WriteImageManifest(m); err != nil {
		t.Fatal(err)
	}
	v, err := s.View(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := s.NativeLowers(v, false)
	if err != nil || !reflect.DeepEqual(actual, []string{s.nativePath(top), s.nativePath(base)}) {
		t.Fatalf("native layers %v, %v", actual, err)
	}
	for i, name := range []string{"container", "fork"} {
		path := filepath.Join(s.Root, name+".json")
		ref := map[string]any{"image_layers": actual}
		if i == 1 {
			ref = map[string]any{"workload": ref}
		}
		if err := storage.WriteJSON(path, ref, 0700, 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.BindRoot(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RemoveImage("multi", "v1"); err != nil {
		t.Fatal(err)
	}
	for _, next := range []string{"container.json", "fork.json", ""} {
		if _, _, err := s.PruneLayers(); err != nil {
			t.Fatal(err)
		}
		for _, id := range m.Layers {
			for _, path := range []string{s.LayerPath(id), s.memberPath(id), s.nativePath(id)} {
				_, err := os.Stat(path)
				if next == "" && !errors.Is(err, os.ErrNotExist) || next != "" && err != nil {
					t.Fatalf("remaining owner %q, stat %s: %v", next, path, err)
				}
			}
		}
		if next != "" {
			if err := os.Remove(filepath.Join(s.Root, next)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestUnrepresentableOverlayUsesPortableView(t *testing.T) {
	s := NewStore(t.TempDir())
	base := storeTestLayer(t, s, layerEntry{"private", "", tar.TypeDir, 0700, 0, 0}, layerEntry{"file", "hello", tar.TypeReg, 0644, 0, 0})
	for _, entry := range []layerEntry{{"private/nested", "ok", tar.TypeReg, 0644, 0, 0}, {"alias", "file", tar.TypeLink, 0644, 0, 0}} {
		top := storeTestLayer(t, s, entry)
		v, err := s.View(t.Context(), ImageManifest{Layers: []string{base, top}})
		if err != nil {
			t.Fatal(err)
		}
		if layers, err := s.NativeLowers(v, false); err != nil || len(layers) != 0 {
			t.Fatalf("native layers for %s: %v, %v", entry.name, layers, err)
		}
		root, err := s.MaterializeRoot(t.Context(), v)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(root, entry.name)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMountedOCILayersMatchMaterialization(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root for kernel OverlayFS, numeric owners and whiteouts")
	}
	s := NewStore(t.TempDir())
	base := storeTestLayer(t, s,
		layerEntry{"dir", "", tar.TypeDir, 0755, 0, 0}, layerEntry{"dir/gone", "old", tar.TypeReg, 0644, 0, 0},
		layerEntry{"keep", "base", tar.TypeReg, 0640, 42, 23}, layerEntry{"remove", "old", tar.TypeReg, 0644, 0, 0},
		layerEntry{"change", "", tar.TypeDir, 0755, 0, 0}, layerEntry{"change/old", "old", tar.TypeReg, 0644, 0, 0})
	top := storeTestLayer(t, s,
		layerEntry{"dir", "", tar.TypeDir, 01755, 33, 34}, layerEntry{"dir/.wh..wh..opq", "", tar.TypeReg, 0, 0, 0},
		layerEntry{".wh.remove", "", tar.TypeReg, 0, 0, 0}, layerEntry{"change", "new", tar.TypeReg, 0644, 0, 0},
		layerEntry{"dir/file", "new", tar.TypeReg, 0750, 51, 52}, layerEntry{"alias", "dir/file", tar.TypeLink, 0750, 51, 52},
		layerEntry{"relative", "dir/file", tar.TypeSymlink, 0777, 41, 42})
	v, err := s.View(t.Context(), ImageManifest{Layers: []string{base, top}})
	if err != nil {
		t.Fatal(err)
	}
	lowers, err := s.NativeLowers(v, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(lowers) == 0 {
		if !v.direct {
			t.Fatal("multi-layer fixture unexpectedly requires a merged view")
		}
		t.Skip("backing filesystem lacks privileged whiteout support")
	}
	reference, err := s.MaterializeRoot(t.Context(), v)
	if err != nil {
		t.Fatal(err)
	}
	upper, work, merged := t.TempDir(), t.TempDir(), t.TempDir()
	if err = MountLowers(lowers, upper, work, merged, nil, false); err != nil {
		if errors.Is(err, unix.EPERM) {
			t.Skip("OverlayFS mounts unavailable")
		}
		t.Fatal(err)
	}
	defer func() {
		if err := UnmountOverlay(merged); err != nil {
			t.Error(err)
		}
	}()
	type info struct {
		mode               fs.FileMode
		uid, gid           uint32
		contents, linkedTo string
	}
	readTree := func(root string) map[string]info {
		tree := map[string]info{}
		hardlinks := map[[2]uint64]string{}
		err := filepath.WalkDir(root, func(path string, ent fs.DirEntry, err error) error {
			if err != nil || path == root {
				return err
			}
			name, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			st, err := ent.Info()
			if err != nil {
				return err
			}
			sys := st.Sys().(*syscall.Stat_t)
			e := info{mode: st.Mode(), uid: sys.Uid, gid: sys.Gid}
			if st.Mode().IsRegular() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				e.contents = string(data)
				key := [2]uint64{uint64(sys.Dev), sys.Ino}
				if first, ok := hardlinks[key]; ok {
					e.linkedTo = first
				} else {
					hardlinks[key] = name
				}
			} else if st.Mode()&os.ModeSymlink != 0 {
				e.contents, err = os.Readlink(path)
				if err != nil {
					return err
				}
			}
			tree[name] = e
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return tree
	}
	if got, want := readTree(merged), readTree(reference); !reflect.DeepEqual(got, want) {
		t.Fatalf("overlay = %#v, materialized = %#v", got, want)
	}
}
