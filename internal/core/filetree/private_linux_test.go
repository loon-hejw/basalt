package filetree

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPrivateImageSnapshotKeepsOverlayMetadata(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for _, name := range []string{"upper", "upper/etc", "workspace", "home", "tmp", "work"} {
		must(t, os.Mkdir(filepath.Join(src, name), 0755))
	}
	a := filepath.Join(src, "upper/etc/value")
	must(t, os.WriteFile(a, []byte("private"), 0640))
	must(t, os.Link(a, filepath.Join(src, "upper/etc/twin")))
	must(t, unix.Setxattr(a, "user.build-data", []byte{0, 255}, 0))
	must(t, os.Symlink("/etc/value", filepath.Join(src, "upper/link")))
	must(t, unix.Setxattr(filepath.Join(src, "upper/etc"), "user.overlay.opaque", []byte("y"), 0))
	must(t, os.WriteFile(filepath.Join(src, "tmp/transient"), []byte("scratch"), 0600))
	var b bytes.Buffer
	must(t, PackPrivate(&b, src, "private-v1", ""))
	_, err := UnpackPrivate(&b, dst, "private-v1")
	must(t, err)
	first, err := os.Stat(filepath.Join(dst, "upper/etc/value"))
	must(t, err)
	if twin, err := os.Stat(filepath.Join(dst, "upper/etc/twin")); err != nil || !os.SameFile(first, twin) {
		t.Fatal("hardlink", err)
	}
	data := make([]byte, 2)
	if _, err := unix.Getxattr(filepath.Join(dst, "upper/etc/twin"), "user.build-data", data); err != nil || !bytes.Equal(data, []byte{0, 255}) {
		t.Fatal(data, err)
	}
	if link, err := os.Readlink(filepath.Join(dst, "upper/link")); err != nil || link != "/etc/value" {
		t.Fatal(link, err)
	}
	val := make([]byte, 1)
	if _, err := unix.Getxattr(filepath.Join(dst, "upper/etc"), "user.overlay.opaque", val); err != nil || string(val) != "y" {
		t.Fatal(val, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "tmp/transient")); !os.IsNotExist(err) {
		t.Fatal("restored scratch data", err)
	}
}
