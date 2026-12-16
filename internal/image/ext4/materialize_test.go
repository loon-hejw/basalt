package ext4

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/rpc"
)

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
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	id, err := store.StoreLayer(&b)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestMergedRootAndGuestDrive(t *testing.T) {
	s := image.NewStore(t.TempDir())
	base := layer(t, s, member{"etc", "", tar.TypeDir, 0755}, member{"etc/retired", "gone", tar.TypeReg, 0644}, member{"gone", "gone", tar.TypeReg, 0644}, member{"kept", "first", tar.TypeReg, 0644})
	upper := layer(t, s, member{"etc/new", "new", tar.TypeReg, 0751}, member{"etc/.wh..wh..opq", "", tar.TypeReg, 0000}, member{".wh.gone", "", tar.TypeReg, 0000}, member{"kept", "replacement", tar.TypeReg, 0600})
	m := image.ImageManifest{Layers: []string{base, upper}, ManifestDigest: "fixture", Env: []string{"FLAG=yes"}, Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-l"}, WorkingDir: "/var"}
	v, err := s.View(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	root, err := s.MaterializeRoot(t.Context(), v)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"etc/retired", "gone", "etc/.wh..wh..opq", ".wh.gone"} {
		if _, err = os.Lstat(filepath.Join(root, p)); !os.IsNotExist(err) {
			t.Fatalf("%s survived: %v", p, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "kept")); err != nil || string(data) != "replacement" {
		t.Fatal(string(data), err)
	}
	var stream bytes.Buffer
	if err = writeTar(context.Background(), &stream, v); err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(&stream)
	var sawFile, sawConfig bool
	for {
		h, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch h.Name {
		case "rootfs/etc/new":
			sawFile = h.Mode == 0751 && h.Uid == 123 && h.Gid == 456
		case "config.json":
			var g rpc.GuestImage
			if err = json.NewDecoder(reader).Decode(&g); err != nil {
				t.Fatal(err)
			}
			sawConfig = len(g.Args) == 2 && g.Args[0] == "/bin/sh" && g.Args[1] == "-l" && len(g.Env) == 1 && g.Env[0] == "FLAG=yes" && g.WorkingDir == "/var"
		}
	}
	if !sawFile || !sawConfig {
		t.Fatal("workload inode or configuration missing")
	}
	build := func(version string) string {
		t.Helper()
		p, e := Materialize(t.Context(), s, m, version)
		if e != nil {
			t.Fatal(e)
		}
		return p
	}
	path := build("guest-v1")
	if again := build("guest-v1"); path != again {
		t.Fatal("unstable cache key")
	}
	if path == build("guest-v2") {
		t.Fatal("guest version missing from key")
	}
	m.ManifestDigest = "other"
	if path == build("guest-v1") {
		t.Fatal("image digest missing from key")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var magic [2]byte
	if _, err = f.ReadAt(magic[:], 1024+56); err != nil || magic != [2]byte{0x53, 0xef} {
		t.Fatal("invalid ext4 superblock", magic, err)
	}
}
