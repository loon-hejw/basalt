package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenVolumeTargetKeepsPhysicalDirectory(t *testing.T) {
	root := t.TempDir()
	fd, err := openVolumeTarget(root, "/workspace/build")
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	st, err := fd.Stat()
	if err != nil {
		t.Fatal(err)
	}
	target, err := os.Stat(filepath.Join(root, "workspace/build"))
	if err != nil || !os.SameFile(st, target) {
		t.Fatal(target, err)
	}
	if err = os.Symlink("workspace", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/alias", "/alias/build", "workspace", "/"} {
		if f, err := openVolumeTarget(root, target); err == nil {
			f.Close()
			t.Errorf("unexpected destination %s", target)
		}
	}
}

func TestOpenVolumeTargetRegularFile(t *testing.T) {
	root := t.TempDir()
	fd, err := openVolumeTargetMode(root, "/etc/keepalived/keepalived.conf", false)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	st, err := os.Lstat(filepath.Join(root, "etc/keepalived/keepalived.conf"))
	if err != nil || !st.Mode().IsRegular() {
		t.Fatalf("expected regular file mount target, got st=%v err=%v", st, err)
	}
	if err := os.Symlink("keepalived.conf", filepath.Join(root, "etc/keepalived/link.conf")); err != nil {
		t.Fatal(err)
	}
	if f, err := openVolumeTargetMode(root, "/etc/keepalived/link.conf", false); err == nil {
		f.Close()
		t.Fatal("accepted symlink as regular-file mount target")
	}
	if f, err := openVolumeTargetMode(root, "/etc/keepalived", false); err == nil {
		f.Close()
		t.Fatal("accepted directory as regular-file mount target")
	}
}
