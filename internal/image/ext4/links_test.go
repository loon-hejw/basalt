package ext4

import (
	"archive/tar"
	"bytes"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/hejw/basalt/internal/image"
)

func TestUsrmergeLinksAndMountPoints(t *testing.T) {
	s := image.NewStore(t.TempDir())
	base := layer(t, s, member{"usr/lib/old", "old", tar.TypeReg, 0444}, member{"lib", "usr/lib", tar.TypeSymlink, 0777}, member{"run", "var/run", tar.TypeSymlink, 0777})
	upper := layer(t, s, member{"lib/.wh.old", "", tar.TypeReg, 0600}, member{"lib/new", "data", tar.TypeRegA, 0444}, member{"aliases/file", "lib/new", tar.TypeLink, 0444}, member{"links/file", "../lib/new", tar.TypeSymlink, 0777})
	m := image.ImageManifest{Layers: []string{base, upper}}
	v, err := s.View(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	if v.Files["lib"].Type != tar.TypeSymlink || v.Files["usr/lib/new"].Size != 4 {
		t.Fatal(v.Files)
	}
	if _, ok := v.Files["usr/lib/old"]; ok {
		t.Fatal("whiteout below a linked directory ignored")
	}
	root, err := s.MaterializeRoot(t.Context(), v)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"lib/new", "aliases/file", "links/file"} {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(b) != "data" {
			t.Fatal(name, string(b), err)
		}
	}
	original := maps.Clone(v.Files)
	var stream bytes.Buffer
	if err = writeTar(t.Context(), &stream, v, "/build/src"); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&stream)
	headers := map[string]tar.Header{}
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		headers[h.Name] = *h
	}
	if headers["rootfs/lib"].Linkname != "usr/lib" || headers["rootfs/build/src"].Typeflag != tar.TypeDir || headers["rootfs/usr/lib/new"].Linkname != "rootfs/aliases/file" {
		t.Fatal(headers)
	}
	if headers["rootfs/run"].Linkname != "var/run" || !reflect.DeepEqual(original, v.Files) {
		t.Fatal("guest mount preparation changed the OCI view")
	}
	if err = writeTar(t.Context(), io.Discard, v, "/lib"); err == nil {
		t.Fatal("accepted alias as mount target")
	}
	replacement := layer(t, s, member{"lib", "", tar.TypeDir, 0755}, member{"lib/local", "upper", tar.TypeReg, 0644})
	v, err = s.View(t.Context(), image.ImageManifest{Layers: []string{base, replacement}})
	if err != nil || v.Files["lib"].Type != tar.TypeDir || v.Files["lib/local"].Size != 5 {
		t.Fatal(v, err)
	}
}

func TestGuestDriveRequiresRegularLayerFile(t *testing.T) {
	s := image.NewStore(t.TempDir())
	id := layer(t, s, member{"one", "old", tar.TypeReg, 0644}, member{"two", "new", tar.TypeReg, 0644})
	v, err := s.View(t.Context(), image.ImageManifest{Layers: []string{id}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.LayerPath(id), "one")
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink("two", path); err != nil {
		t.Fatal(err)
	}
	if err = writeTar(t.Context(), io.Discard, v); err == nil {
		t.Fatal("accepted a changed layer file type")
	}
}
