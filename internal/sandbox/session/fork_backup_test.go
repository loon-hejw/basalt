//go:build darwin || linux

package session

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/snapshot"
	"github.com/hejw/basalt/internal/workspace"
)

func TestForkRestoredOnNewHostKeepsItsBaseAndParent(t *testing.T) {
	remote, err := (snapshot.Profile{Directory: t.TempDir()}).Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	manager := func() *Manager {
		return &Manager{tasksDir: t.TempDir(), version: "test-runtime", stores: map[string]snapshot.Backend{"remote": remote}}
	}
	src, dst := manager(), manager()
	task := Task{ID: "0123456789abcdef01234567", ForkParent: "0123456789abcdef01234568", Runtime: src.version, Storage: "remote"}
	work := filepath.Join(src.path(task.ID), "workspace")
	if err = os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(work, "draft")
	if err = os.WriteFile(file, []byte("checkpoint"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(src.path(task.ID), "fork-base.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	err = filetree.Pack(f, work, workspace.FilesFormat)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, []byte("child"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = src.push(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	if err = dst.StartWorkspace(t.Context(), task.ID, task.Storage, nil); err != nil {
		t.Fatal(err)
	}
	restored, err := dst.load(task.ID)
	if err != nil || restored.ForkParent != task.ForkParent {
		t.Fatal(restored, err)
	}
	base, err := os.Open(filepath.Join(dst.path(task.ID), "fork-base.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	checkpoint := t.TempDir()
	if err = filetree.Unpack(base, checkpoint, workspace.FilesFormat); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(checkpoint, "draft"))
	if err != nil || string(data) != "checkpoint" {
		t.Fatal(string(data), err)
	}
	data, err = os.ReadFile(filepath.Join(dst.path(task.ID), "workspace", "draft"))
	if err != nil || string(data) != "child" {
		t.Fatal(string(data), err)
	}
}

func TestRelocateVenvKeepsOtherHardlink(t *testing.T) {
	work := t.TempDir()
	bin := filepath.Join(work, ".venv", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(bin, "tool")
	alias := filepath.Join(work, "original")
	const original = "#!/old/.venv/bin/python\n"
	if err := os.WriteFile(script, []byte(original), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(script, alias); err != nil {
		t.Fatal(err)
	}
	if err := relocateVenv(work, "/old", "/new"); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{alias: original, script: "#!/new/.venv/bin/python\n"} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", path, got, err)
		}
	}
	if err := os.WriteFile(alias, append([]byte(original), bytes.Repeat([]byte(" "), 8192)...), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(alias, (1<<20)+1); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(alias, filepath.Join(bin, "large")); err != nil {
		t.Fatal(err)
	}
	if err := relocateVenv(work, "/old", "/new"); err == nil {
		t.Fatal("oversize launcher accepted")
	}
}
