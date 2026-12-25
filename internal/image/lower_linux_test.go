package image

import (
	"archive/tar"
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
	writeTarFile(t, archive, sampleRootfs...)
	must(t, s.Import(archive, "one", "v1"))
	m, err := s.ReadImageManifest("one", "v1")
	if err != nil || len(m.Layers) != 1 {
		t.Fatalf("first import: %+v, %v", m, err)
	}
	id := m.Layers[0]
	first, err := os.Stat(s.nativePath(id))
	must(t, err)
	for _, tag := range []string{"v2", "v1"} {
		must(t, s.Import(archive, "one", tag))
	}
	if st, err := os.Stat(s.nativePath(id)); err != nil || !os.SameFile(first, st) {
		t.Fatalf("reimport replaced native layer: %v", err)
	}
	must(t, os.WriteFile(archive, []byte("truncated tar header"), 0600))
	if s.Import(archive, "one", "v1") == nil {
		t.Fatal("truncated replacement succeeded")
	}
	for _, tag := range []string{"v1", "v2"} {
		if m, err := s.ReadImageManifest("one", tag); err != nil || !reflect.DeepEqual(m.Layers, []string{id}) {
			t.Fatalf("tag %s changed: %+v, %v", tag, m, err)
		}
	}
	must(t, os.RemoveAll(s.nativePath(id)))
	must(t, os.Remove(s.memberPath(id)))
	v, err := s.View(t.Context(), m)
	must(t, err)
	path, layers, err := s.SandboxRoot(t.Context(), v, false)
	if err != nil || len(layers) != 0 {
		t.Fatalf("legacy store: %s, %v, %v", path, layers, err)
	}
	if content, err := os.ReadFile(filepath.Join(path, "bin/hello")); err != nil || len(content) == 0 {
		t.Fatalf("legacy payload: %q, %v", content, err)
	}
}

func TestLayerPinsSurviveTagRemoval(t *testing.T) {
	s := NewStore(t.TempDir())
	base := storeTestLayer(t, s, tarEntry{"data", "shared", tar.TypeReg, 0644, 0, 0})
	top := storeTestLayer(t, s, tarEntry{"alias", "data", tar.TypeSymlink, 0777, 0, 0})
	m := ImageManifest{Name: "multi", Tag: "v1", Layers: []string{base, top}}
	must(t, s.WriteImageManifest(m))
	v, err := s.View(t.Context(), m)
	must(t, err)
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
		must(t, storage.WriteJSON(path, ref, 0700, 0600))
		must(t, s.BindRoot(path))
	}
	must(t, s.RemoveImage("multi", "v1"))
	for _, next := range []string{"container.json", "fork.json", ""} {
		_, _, err := s.PruneLayers()
		must(t, err)
		for _, id := range m.Layers {
			for _, path := range []string{s.LayerPath(id), s.memberPath(id), s.nativePath(id)} {
				_, err := os.Stat(path)
				if next == "" && !errors.Is(err, os.ErrNotExist) || next != "" && err != nil {
					t.Fatalf("remaining owner %q, stat %s: %v", next, path, err)
				}
			}
		}
		if next != "" {
			must(t, os.Remove(filepath.Join(s.Root, next)))
		}
	}
}

func TestUnrepresentableOverlayUsesPortableView(t *testing.T) {
	s := NewStore(t.TempDir())
	base := storeTestLayer(t, s, tarEntry{"private", "", tar.TypeDir, 0700, 0, 0}, tarEntry{"file", "hello", tar.TypeReg, 0644, 0, 0})
	for _, entry := range []tarEntry{{"private/nested", "ok", tar.TypeReg, 0644, 0, 0}, {"alias", "file", tar.TypeLink, 0644, 0, 0}} {
		top := storeTestLayer(t, s, entry)
		v, err := s.View(t.Context(), ImageManifest{Layers: []string{base, top}})
		must(t, err)
		if layers, err := s.NativeLowers(v, false); err != nil || len(layers) != 0 {
			t.Fatalf("native layers for %s: %v, %v", entry.name, layers, err)
		}
		root, err := s.MaterializeRoot(t.Context(), v)
		must(t, err)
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
		tarEntry{"dir", "", tar.TypeDir, 0755, 0, 0}, tarEntry{"dir/gone", "old", tar.TypeReg, 0644, 0, 0},
		tarEntry{"keep", "base", tar.TypeReg, 0640, 42, 23}, tarEntry{"remove", "old", tar.TypeReg, 0644, 0, 0},
		tarEntry{"change", "", tar.TypeDir, 0755, 0, 0}, tarEntry{"change/old", "old", tar.TypeReg, 0644, 0, 0})
	top := storeTestLayer(t, s,
		tarEntry{"dir", "", tar.TypeDir, 01755, 33, 34}, tarEntry{"dir/.wh..wh..opq", "", tar.TypeReg, 0, 0, 0},
		tarEntry{".wh.remove", "", tar.TypeReg, 0, 0, 0}, tarEntry{"change", "new", tar.TypeReg, 0644, 0, 0},
		tarEntry{"dir/file", "new", tar.TypeReg, 0750, 51, 52}, tarEntry{"alias", "dir/file", tar.TypeLink, 0750, 51, 52},
		tarEntry{"relative", "dir/file", tar.TypeSymlink, 0777, 41, 42})
	v, err := s.View(t.Context(), ImageManifest{Layers: []string{base, top}})
	must(t, err)
	lowers, err := s.NativeLowers(v, true)
	must(t, err)
	if len(lowers) == 0 {
		if !v.direct {
			t.Fatal("multi-layer fixture unexpectedly requires a merged view")
		}
		t.Skip("backing filesystem lacks privileged whiteout support")
	}
	reference, err := s.MaterializeRoot(t.Context(), v)
	must(t, err)
	upper, work, merged := t.TempDir(), t.TempDir(), t.TempDir()
	if err = MountLowers(lowers, upper, work, merged, nil, false); errors.Is(err, unix.EPERM) {
		t.Skip("OverlayFS mounts unavailable")
	} else {
		must(t, err)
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
		tree, hardlinks := map[string]info{}, map[[2]uint64]string{}
		must(t, filepath.WalkDir(root, func(path string, ent fs.DirEntry, err error) error {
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
				if e.contents, err = os.Readlink(path); err != nil {
					return err
				}
			}
			tree[name] = e
			return nil
		}))
		return tree
	}
	if got, want := readTree(merged), readTree(reference); !reflect.DeepEqual(got, want) {
		t.Fatalf("overlay = %#v, materialized = %#v", got, want)
	}
}
