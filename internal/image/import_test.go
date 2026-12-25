package image

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type tarEntry struct {
	name, value string
	kind        byte
	mode        int64
	uid, gid    int
}

func buildTar(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 && e.kind != tar.TypeReg {
			mode = 0755
		}
		h := tar.Header{Name: e.name, Typeflag: e.kind, Mode: mode, Uid: e.uid, Gid: e.gid}
		switch e.kind {
		case tar.TypeReg, 0:
			h.Size = int64(len(e.value))
		case tar.TypeSymlink, tar.TypeLink:
			h.Linkname = e.value
		}
		must(t, tw.WriteHeader(&h))
		if h.Size > 0 {
			_, err := tw.Write([]byte(e.value))
			must(t, err)
		}
	}
	must(t, tw.Close())
	return buf.Bytes()
}

func writeTarFile(t *testing.T, path string, entries ...tarEntry) {
	t.Helper()
	must(t, os.WriteFile(path, buildTar(t, entries...), 0600))
}

func storeTestLayer(t *testing.T, s *Store, entries ...tarEntry) string {
	t.Helper()
	id, err := s.StoreLayer(bytes.NewReader(buildTar(t, entries...)))
	must(t, err)
	return id
}

var sampleRootfs = []tarEntry{
	{"bin/", "", tar.TypeDir, 0755, 0, 0},
	{"bin/hello", "hi\n", tar.TypeReg, 0644, 0, 0},
	{"bin/link", "hello", tar.TypeSymlink, 0777, 0, 0},
}

func TestImport(t *testing.T) {
	tmp := t.TempDir()
	tarPath := filepath.Join(tmp, "rootfs.tar")
	writeTarFile(t, tarPath, sampleRootfs...)
	s := NewStore(filepath.Join(tmp, "store"))
	must(t, s.Import(tarPath, "test", "v1"))

	m, err := s.ReadImageManifest("test", "v1")
	must(t, err)
	if len(m.Layers) != 1 || m.Name != "test" || m.Tag != "v1" || m.PulledAt.IsZero() {
		t.Fatalf("manifest = %+v", m)
	}
	layerDir := s.LayerPath(m.Layers[0])
	if got, err := os.ReadFile(filepath.Join(layerDir, "bin", "hello")); err != nil || string(got) != "hi\n" {
		t.Errorf("extracted content = %q (%v)", got, err)
	}
	if target, err := os.Readlink(filepath.Join(layerDir, "bin", "link")); err != nil || target != "hello" {
		t.Errorf("symlink target = %q (%v)", target, err)
	}
}

func TestImportRejectsTraversal(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	must(t, os.MkdirAll(outside, 0755))
	cases := []struct {
		name      string
		entries   []tarEntry
		checkPath string
	}{
		{"path-traversal", []tarEntry{{"../escape", "", tar.TypeReg, 0644, 0, 0}}, ""},
		{"symlink-root", []tarEntry{{"evil", "/", tar.TypeSymlink, 0777, 0, 0}, {"evil/x", "", tar.TypeReg, 0644, 0, 0}}, "/x"},
		{"symlink-writable", []tarEntry{{"evil", outside, tar.TypeSymlink, 0777, 0, 0}, {"evil/x", "", tar.TypeReg, 0644, 0, 0}}, filepath.Join(outside, "x")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			tarPath := filepath.Join(tmp, "evil.tar")
			writeTarFile(t, tarPath, tc.entries...)
			if NewStore(filepath.Join(tmp, "store")).Import(tarPath, "evil", "v1") == nil {
				t.Fatal("expected Import to reject traversal")
			}
			if tc.checkPath != "" {
				if _, err := os.Lstat(tc.checkPath); err == nil {
					t.Fatalf("traversal escaped: %s created", tc.checkPath)
				}
			}
		})
	}
}

func TestExtractRequiresRegularDestination(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "original")
	must(t, os.WriteFile(file, []byte("original"), 0600))
	must(t, os.Symlink("original", filepath.Join(dir, "alias")))
	if ExtractTar(bytes.NewReader(buildTar(t, tarEntry{"alias", "x", tar.TypeReg, 0600, 0, 0})), dir) == nil {
		t.Fatal("accepted a symlink as regular output")
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "original" {
		t.Fatalf("original file %q: %v", got, err)
	}
}

func TestLayerLimits(t *testing.T) {
	data := append(buildTar(t, sampleRootfs...), make([]byte, 512)...)
	store := NewStore(t.TempDir())
	t.Setenv("BASALT_IMAGE_LAYER_MAX_BYTES", strconv.Itoa(len(data)))
	want := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
	if id, err := store.StoreLayer(bytes.NewReader(data)); err != nil || id != want {
		t.Fatalf("exact fit: got %q, %v; want %s", id, err, want)
	}
	if _, err := store.StoreLayer(bytes.NewReader(append(data, 0))); err == nil || !strings.Contains(err.Error(), "uncompressed bytes") {
		t.Fatalf("extra padding: %v", err)
	}
	t.Setenv("BASALT_IMAGE_LAYER_MAX_BYTES", "511")
	if err := ExtractTar(bytes.NewReader(data), t.TempDir()); err == nil || !strings.Contains(err.Error(), "uncompressed bytes") {
		t.Fatalf("partial header at byte limit: %v", err)
	}

	t.Setenv("BASALT_IMAGE_LAYER_MAX_BYTES", "")
	t.Setenv("BASALT_IMAGE_LAYER_MAX_ENTRIES", "2")
	for _, tc := range []struct {
		name    string
		entries []tarEntry
		wantErr string
	}{
		{"shared parent", []tarEntry{{"dir/a", "", tar.TypeReg, 0700, 0, 0}, {"dir/", "", tar.TypeDir, 0700, 0, 0}}, ""},
		{"implicit directories", []tarEntry{{"dir/sub/a", "", tar.TypeReg, 0700, 0, 0}}, "filesystem paths"},
		{"duplicate members", []tarEntry{{"a", "", tar.TypeReg, 0700, 0, 0}, {"a", "", tar.TypeReg, 0700, 0, 0}, {"a", "", tar.TypeReg, 0700, 0, 0}}, "tar entries"},
		{"skipped members", []tarEntry{{"unused/sub/fifo", "", tar.TypeFifo, 0700, 0, 0}, {"a", "", tar.TypeReg, 0700, 0, 0}, {"b", "", tar.TypeReg, 0700, 0, 0}}, "tar entries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ExtractTar(bytes.NewReader(buildTar(t, tc.entries...)), t.TempDir())
			if tc.wantErr == "" {
				must(t, err)
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want %s error, got %v", tc.wantErr, err)
			}
		})
	}

	dir := t.TempDir()
	logicalTar := buildTar(t, tarEntry{"first", "abc", tar.TypeReg, 0600, 0, 0}, tarEntry{"second", "abc", tar.TypeReg, 0600, 0, 0})
	if err := unpackLayerEntries(tar.NewReader(bytes.NewReader(logicalTar)), dir, nil, 5, 2); err == nil || !strings.Contains(err.Error(), "logical file bytes") {
		t.Fatalf("cumulative size: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "second")); !os.IsNotExist(err) {
		t.Fatalf("over-budget file was opened: %v", err)
	}

	for _, key := range []string{"BASALT_IMAGE_LAYER_MAX_BYTES", "BASALT_IMAGE_LAYER_MAX_ENTRIES"} {
		for _, value := range []string{"0", "-1", "invalid"} {
			t.Run(key+"/"+value, func(t *testing.T) {
				t.Setenv(key, value)
				if err := ExtractTar(bytes.NewReader(nil), t.TempDir()); err == nil || !strings.Contains(err.Error(), key) {
					t.Fatalf("invalid configuration: %v", err)
				}
			})
		}
	}
}
