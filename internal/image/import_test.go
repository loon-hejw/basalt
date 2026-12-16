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

// writeTestTar builds a small uncompressed tar at path with a dir, a file, and
// a symlink, mimicking a minimal rootfs.
func writeTestTar(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	tw := tar.NewWriter(f)
	defer tw.Close()

	// directory: bin/
	if err := tw.WriteHeader(&tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
		t.Fatal(err)
	}
	// file: bin/hello
	content := []byte("hi\n")
	if err := tw.WriteHeader(&tar.Header{Name: "bin/hello", Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	// symlink: bin/link -> hello
	if err := tw.WriteHeader(&tar.Header{Name: "bin/link", Typeflag: tar.TypeSymlink, Linkname: "hello", Mode: 0777}); err != nil {
		t.Fatal(err)
	}
}

func TestImport(t *testing.T) {
	tmp := t.TempDir()
	tarPath := filepath.Join(tmp, "rootfs.tar")
	writeTestTar(t, tarPath)

	s := NewStore(filepath.Join(tmp, "store"))
	if err := s.Import(tarPath, "test", "v1"); err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	m, err := s.ReadImageManifest("test", "v1")
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if len(m.Layers) != 1 {
		t.Fatalf("expected 1 layer, got %d", len(m.Layers))
	}
	layerDir := s.LayerPath(m.Layers[0])

	got, err := os.ReadFile(filepath.Join(layerDir, "bin", "hello"))
	if err != nil {
		t.Fatalf("read extracted file: %v", err)
	}
	if string(got) != "hi\n" {
		t.Errorf("extracted content = %q, want %q", got, "hi\n")
	}
	link := filepath.Join(layerDir, "bin", "link")
	if target, err := os.Readlink(link); err != nil || target != "hello" {
		t.Errorf("symlink target = %q (err %v), want %q", target, err, "hello")
	}
	if m.Name != "test" || m.Tag != "v1" || m.PulledAt.IsZero() {
		t.Errorf("manifest = %+v", m)
	}
}

func TestImportRejectsPathTraversal(t *testing.T) {
	tmp := t.TempDir()
	tarPath := filepath.Join(tmp, "evil.tar")
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	// Malicious entry trying to escape the layer dir.
	_ = tw.WriteHeader(&tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0644, Size: 0})
	tw.Close()
	f.Close()

	s := NewStore(filepath.Join(tmp, "store"))
	if err := s.Import(tarPath, "evil", "v1"); err == nil {
		t.Error("expected Import to reject path traversal, got nil error")
	}
}

func TestImportRejectsSymlinkTraversal(t *testing.T) {
	tmp := t.TempDir()
	tarPath := filepath.Join(tmp, "evil.tar")
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	// 1) a symlink "evil" -> "/" (lexically legal: target is not validated)
	if err := tw.WriteHeader(&tar.Header{Name: "evil", Typeflag: tar.TypeSymlink, Linkname: "/", Mode: 0777}); err != nil {
		t.Fatal(err)
	}
	// 2) a regular file "evil/x" — would write through the symlink to /x
	if err := tw.WriteHeader(&tar.Header{Name: "evil/x", Typeflag: tar.TypeReg, Mode: 0644, Size: 0}); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	f.Close()

	s := NewStore(filepath.Join(tmp, "store"))
	if err := s.Import(tarPath, "evil", "v1"); err == nil {
		t.Error("expected Import to reject symlink traversal, got nil error")
	}
	if _, err := os.Lstat("/x"); err == nil {
		t.Fatal("symlink traversal escaped: /x was created")
	}
}

// TestImportRejectsSymlinkTraversalWritableTarget targets a writable directory
// outside dest. Unlike the "/"-targeted case (which the OS blocks via file
// permissions when not root), this proves the guard itself stops the escape:
// without ensureNoSymlinkInParents the file would be written into outside/x.
func TestImportRejectsSymlinkTraversalWritableTarget(t *testing.T) {
	tmp := t.TempDir()
	outside := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}

	tarPath := filepath.Join(tmp, "evil.tar")
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	// symlink "evil" -> the writable outside dir (linkname not validated).
	if err := tw.WriteHeader(&tar.Header{Name: "evil", Typeflag: tar.TypeSymlink, Linkname: outside, Mode: 0777}); err != nil {
		t.Fatal(err)
	}
	// regular file "evil/x" — would be written through the symlink to outside/x.
	if err := tw.WriteHeader(&tar.Header{Name: "evil/x", Typeflag: tar.TypeReg, Mode: 0644, Size: 0}); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	f.Close()

	s := NewStore(filepath.Join(tmp, "store"))
	if err := s.Import(tarPath, "evil", "v1"); err == nil {
		t.Error("expected Import to reject symlink traversal, got nil error")
	}
	if _, err := os.Lstat(filepath.Join(outside, "x")); err == nil {
		t.Fatal("symlink traversal escaped: outside/x was created")
	}
}

func TestExtractRequiresRegularDestination(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "original")
	if err := os.WriteFile(file, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("original", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	archive := tar.NewWriter(&data)
	if err := archive.WriteHeader(&tar.Header{Name: "alias", Mode: 0600, Size: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ExtractTar(&data, dir); err == nil {
		t.Fatal("accepted a symlink as regular output")
	}
	got, err := os.ReadFile(file)
	if err != nil || string(got) != "original" {
		t.Fatalf("original file %q: %v", got, err)
	}
}

func TestLayerUncompressedByteLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rootfs.tar")
	writeTestTar(t, path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, make([]byte, 512)...) // Padding after the tar end marker is part of the DiffID.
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
}

func TestLayerEntryLimits(t *testing.T) {
	t.Setenv("BASALT_IMAGE_LAYER_MAX_ENTRIES", "2")
	for _, tc := range []struct {
		name    string
		headers []tar.Header
		wantErr string
	}{
		{"shared parent", []tar.Header{{Name: "dir/a"}, {Name: "dir/", Typeflag: tar.TypeDir}}, ""},
		{"implicit directories", []tar.Header{{Name: "dir/sub/a"}}, "filesystem paths"},
		{"duplicate members", []tar.Header{{Name: "a"}, {Name: "a"}, {Name: "a"}}, "tar entries"},
		{"skipped members", []tar.Header{{Name: "unused/sub/fifo", Typeflag: tar.TypeFifo}, {Name: "a"}, {Name: "b"}}, "tar entries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var data bytes.Buffer
			tw := tar.NewWriter(&data)
			for _, h := range tc.headers {
				h.Mode = 0700
				if err := tw.WriteHeader(&h); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			err := ExtractTar(&data, t.TempDir())
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want %s error, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestLayerLogicalFileBytes(t *testing.T) {
	var data bytes.Buffer
	tw := tar.NewWriter(&data)
	for _, name := range []string{"first", "second"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: 3, Mode: 0600}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("abc")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// Exercise the file-size budget independently of the tar headers and padding.
	err := unpackLayerEntries(tar.NewReader(&data), dir, nil, 5, 2)
	if err == nil || !strings.Contains(err.Error(), "logical file bytes") {
		t.Fatalf("cumulative size: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "second")); !os.IsNotExist(err) {
		t.Fatalf("over-budget file was opened: %v", err)
	}
}

func TestLayerLimitsRejectInvalidConfiguration(t *testing.T) {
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
