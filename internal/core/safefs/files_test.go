package safefs

import (
	"os"
	"path/filepath"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestMetadataAndWorkspaceModes(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	must(t, err)
	defer root.Close()
	for _, name := range []string{"tool", "task.json"} {
		must(t, os.WriteFile(filepath.Join(dir, name), nil, 0700))
	}
	must(t, WriteFile(root, "tool", []byte("content")))
	must(t, WriteJSON(dir, "task.json", map[string]string{"state": "running"}))
	for name, mode := range map[string]os.FileMode{"tool": 0700, "task.json": 0600} {
		if info, err := root.Stat(name); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v %v", name, info, err)
		}
	}
}

func TestWriteConfigReplacesImageLink(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	must(t, err)
	defer root.Close()
	must(t, root.WriteFile("original", []byte("original"), 0600))
	must(t, root.Symlink("original", "resolv.conf"))
	if WriteFile(root, "resolv.conf", []byte("ordinary")) == nil {
		t.Fatal("ordinary writes must reject links")
	}
	must(t, WriteConfig(root, "resolv.conf", []byte("new")))
	if old, err := root.ReadFile("original"); err != nil || string(old) != "original" {
		t.Fatal(string(old), err)
	}
	if st, err := root.Lstat("resolv.conf"); err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0644 {
		t.Fatal(st, err)
	}
}
