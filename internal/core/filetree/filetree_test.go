package filetree

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceRoundTrip(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	tree, script := filepath.Join(src, "tools"), filepath.Join(src, "tools", "hello")
	must(t, os.Mkdir(tree, 0750))
	must(t, os.WriteFile(script, []byte("hello"), 0750))
	must(t, os.Symlink("tools/hello", filepath.Join(src, "entry")))
	mtime := time.Unix(1700000000, 0)
	for _, p := range []string{tree, script} {
		must(t, os.Chmod(p, 0750))
		must(t, os.Chtimes(p, mtime, mtime))
	}
	var archive bytes.Buffer
	must(t, Pack(&archive, src, "task/runtime"))
	must(t, Unpack(bytes.NewReader(archive.Bytes()), dst, "task/runtime"))
	for _, p := range []string{"tools", "tools/hello"} {
		st, err := os.Stat(filepath.Join(dst, p))
		if err != nil || st.Mode().Perm() != 0750 || !st.ModTime().Equal(mtime) {
			t.Fatalf("restored %s: %v, %v", p, st, err)
		}
	}
	if link, err := os.Readlink(filepath.Join(dst, "entry")); err != nil || link != "tools/hello" {
		t.Fatalf("restored link %q: %v", link, err)
	}
	if data, err := os.ReadFile(filepath.Join(dst, "entry")); err != nil || string(data) != "hello" {
		t.Fatalf("restored file %q: %v", data, err)
	}
	if Unpack(bytes.NewReader(archive.Bytes()), t.TempDir(), "task/updated") == nil {
		t.Fatal("restored incompatible runtime")
	}
	if Unpack(bytes.NewReader(archive.Bytes()[:archive.Len()-2]), t.TempDir(), "task/runtime") == nil {
		t.Fatal("accepted interrupted transfer")
	}
}

func TestRejectInvalidArchiveEntries(t *testing.T) {
	for _, header := range []tar.Header{
		{Name: "workspace/../outside", Typeflag: tar.TypeReg},
		{Name: "workspace/link", Typeflag: tar.TypeSymlink, Linkname: "../outside"},
		{Name: "workspace/device", Typeflag: tar.TypeFifo},
	} {
		t.Run(header.Name, func(t *testing.T) {
			var data bytes.Buffer
			gz := gzip.NewWriter(&data)
			tw := tar.NewWriter(gz)
			must(t, tw.WriteHeader(&tar.Header{Name: "runtime", Size: 2}))
			_, err := io.WriteString(tw, "v1")
			must(t, err)
			must(t, tw.WriteHeader(&header))
			must(t, tw.Close())
			must(t, gz.Close())
			if Unpack(&data, t.TempDir(), "v1") == nil {
				t.Fatal("accepted invalid archive entry")
			}
		})
	}
}

func TestReceiveRejectsPartialArchiveAndTrimsPreviousBlobs(t *testing.T) {
	store := BlobStore(t.TempDir())
	archive := func(value string) (ManifestEntry, []byte) {
		e := ManifestEntry{Path: "file", Kind: "file", Mode: 0600, Size: int64(len(value)), Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(value)))}
		var b bytes.Buffer
		must(t, WriteDelta(&b, Manifest{e}, map[string]bool{e.Digest: true}, func(ManifestEntry) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewBufferString(value)), nil
		}))
		return e, b.Bytes()
	}
	old, first := archive("first")
	newer, second := archive("second")
	_, err := store.Receive(bytes.NewReader(first), 1<<20)
	must(t, err)
	if _, err := store.Receive(bytes.NewReader(second[:len(second)-3]), 1<<20); err == nil {
		t.Fatal("accepted incomplete gzip trailer")
	}
	if has, err := store.Has(newer); err != nil || has {
		t.Fatal("partial upload published", err)
	}
	m, err := store.Receive(bytes.NewReader(second), 1<<20)
	must(t, err)
	must(t, store.Trim(newer.Size, m))
	if has, err := store.Has(old); err != nil || has {
		t.Fatal("old content retained over budget", err)
	}
	if has, err := store.Has(newer); err != nil || !has {
		t.Fatal("current content missing", err)
	}
	if entries, err := os.ReadDir(string(store)); err != nil || len(entries) != 1 {
		t.Fatal("temporary files retained", entries, err)
	}
}
