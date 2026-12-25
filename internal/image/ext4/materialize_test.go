package ext4

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/rpc"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type member struct {
	name, data string
	kind       byte
	mode       int64
}

func layer(t *testing.T, store *image.Store, entries ...member) string {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.kind, Mode: e.mode, Uid: 123, Gid: 456, Size: int64(len(e.data))}
		if e.kind == tar.TypeSymlink || e.kind == tar.TypeLink {
			h.Linkname, h.Size, e.data = e.data, 0, ""
		}
		must(t, w.WriteHeader(h))
		_, err := io.WriteString(w, e.data)
		must(t, err)
	}
	must(t, w.Close())
	id, err := store.StoreLayer(&b)
	must(t, err)
	return id
}

func TestMergedRootAndGuestDrive(t *testing.T) {
	s := image.NewStore(t.TempDir())
	base := layer(t, s, member{"etc", "", tar.TypeDir, 0755}, member{"etc/retired", "gone", tar.TypeReg, 0644}, member{"gone", "gone", tar.TypeReg, 0644}, member{"kept", "first", tar.TypeReg, 0644})
	upper := layer(t, s, member{"etc/new", "new", tar.TypeReg, 0751}, member{"etc/.wh..wh..opq", "", tar.TypeReg, 0000}, member{".wh.gone", "", tar.TypeReg, 0000}, member{"kept", "replacement", tar.TypeReg, 0600})
	m := image.ImageManifest{Layers: []string{base, upper}, ManifestDigest: "fixture", Env: []string{"FLAG=yes"}, Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-l"}, WorkingDir: "/var"}
	v, err := s.View(t.Context(), m)
	must(t, err)
	root, err := s.MaterializeRoot(t.Context(), v)
	must(t, err)
	for _, p := range []string{"etc/retired", "gone", "etc/.wh..wh..opq", ".wh.gone"} {
		if _, err = os.Lstat(filepath.Join(root, p)); !os.IsNotExist(err) {
			t.Fatalf("%s survived: %v", p, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "kept")); err != nil || string(data) != "replacement" {
		t.Fatal(string(data), err)
	}
	var stream bytes.Buffer
	must(t, writeTar(context.Background(), &stream, v))
	reader := tar.NewReader(&stream)
	var sawFile, sawConfig bool
	for {
		h, err := reader.Next()
		if err == io.EOF {
			break
		}
		must(t, err)
		switch h.Name {
		case "rootfs/etc/new":
			sawFile = h.Mode == 0751 && h.Uid == 123 && h.Gid == 456
		case "config.json":
			var g rpc.GuestImage
			must(t, json.NewDecoder(reader).Decode(&g))
			sawConfig = len(g.Args) == 2 && g.Args[0] == "/bin/sh" && g.Args[1] == "-l" && len(g.Env) == 1 && g.Env[0] == "FLAG=yes" && g.WorkingDir == "/var"
		}
	}
	if !sawFile || !sawConfig {
		t.Fatal("workload inode or configuration missing")
	}
	build := func(version string) string { t.Helper(); p, e := Materialize(t.Context(), s, m, version); must(t, e); return p }
	path := build("guest-v1")
	if path != build("guest-v1") || path == build("guest-v2") {
		t.Fatal("cache key mismatch")
	}
	m.ManifestDigest = "other"
	if path == build("guest-v1") {
		t.Fatal("image digest missing from key")
	}
	f, err := os.Open(path)
	must(t, err)
	defer f.Close()
	var magic [2]byte
	if _, err = f.ReadAt(magic[:], 1024+56); err != nil || magic != [2]byte{0x53, 0xef} {
		t.Fatal("invalid ext4 superblock", magic, err)
	}
}

func TestUsrmergeLinksAndMountPoints(t *testing.T) {
	s := image.NewStore(t.TempDir())
	base := layer(t, s, member{"usr/lib/old", "old", tar.TypeReg, 0444}, member{"lib", "usr/lib", tar.TypeSymlink, 0777}, member{"run", "var/run", tar.TypeSymlink, 0777})
	upper := layer(t, s, member{"lib/.wh.old", "", tar.TypeReg, 0600}, member{"lib/new", "data", tar.TypeRegA, 0444}, member{"aliases/file", "lib/new", tar.TypeLink, 0444}, member{"links/file", "../lib/new", tar.TypeSymlink, 0777})
	v, err := s.View(t.Context(), image.ImageManifest{Layers: []string{base, upper}})
	must(t, err)
	if v.Files["lib"].Type != tar.TypeSymlink || v.Files["usr/lib/new"].Size != 4 {
		t.Fatal(v.Files)
	}
	if _, ok := v.Files["usr/lib/old"]; ok {
		t.Fatal("whiteout below a linked directory ignored")
	}
	root, err := s.MaterializeRoot(t.Context(), v)
	must(t, err)
	for _, name := range []string{"lib/new", "aliases/file", "links/file"} {
		if b, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(b) != "data" {
			t.Fatal(name, string(b), err)
		}
	}
	original := maps.Clone(v.Files)
	var stream bytes.Buffer
	must(t, writeTar(t.Context(), &stream, v, "/build/src"))
	tr, headers := tar.NewReader(&stream), map[string]tar.Header{}
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		must(t, e)
		headers[h.Name] = *h
	}
	if headers["rootfs/lib"].Linkname != "usr/lib" || headers["rootfs/build/src"].Typeflag != tar.TypeDir || headers["rootfs/usr/lib/new"].Linkname != "rootfs/aliases/file" {
		t.Fatal(headers)
	}
	if headers["rootfs/run"].Linkname != "var/run" || !reflect.DeepEqual(original, v.Files) {
		t.Fatal("guest mount preparation changed the OCI view")
	}
	if writeTar(t.Context(), io.Discard, v, "/lib") == nil {
		t.Fatal("accepted alias as mount target")
	}
	replacement := layer(t, s, member{"lib", "", tar.TypeDir, 0755}, member{"lib/local", "upper", tar.TypeReg, 0644})
	if v, err = s.View(t.Context(), image.ImageManifest{Layers: []string{base, replacement}}); err != nil || v.Files["lib"].Type != tar.TypeDir || v.Files["lib/local"].Size != 5 {
		t.Fatal(v, err)
	}
}

func TestGuestDriveRequiresRegularLayerFile(t *testing.T) {
	s := image.NewStore(t.TempDir())
	id := layer(t, s, member{"one", "old", tar.TypeReg, 0644}, member{"two", "new", tar.TypeReg, 0644})
	v, err := s.View(t.Context(), image.ImageManifest{Layers: []string{id}})
	must(t, err)
	path := filepath.Join(s.LayerPath(id), "one")
	must(t, os.Remove(path))
	must(t, os.Symlink("two", path))
	if writeTar(t.Context(), io.Discard, v) == nil {
		t.Fatal("accepted a changed layer file type")
	}
}
