//go:build darwin || linux

package session

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/snapshot"
	"github.com/hejw/basalt/internal/workspace"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestForkRestoredOnNewHostKeepsItsBaseAndParent(t *testing.T) {
	remote, err := (snapshot.Profile{Directory: t.TempDir()}).Open(t.Context())
	must(t, err)
	newMgr := func() *Manager {
		return &Manager{tasksDir: t.TempDir(), version: "test-runtime", stores: map[string]snapshot.Backend{"remote": remote}}
	}
	src, dst := newMgr(), newMgr()
	task := Task{ID: "0123456789abcdef01234567", ForkParent: "0123456789abcdef01234568", Runtime: src.version, Storage: "remote"}
	work := filepath.Join(src.path(task.ID), "workspace")
	must(t, os.MkdirAll(work, 0700))
	file := filepath.Join(work, "draft")
	must(t, os.WriteFile(file, []byte("checkpoint"), 0600))
	f, err := os.Create(filepath.Join(src.path(task.ID), "fork-base.tar.gz"))
	must(t, err)
	err = filetree.Pack(f, work, workspace.FilesFormat)
	f.Close()
	must(t, err)
	must(t, os.WriteFile(file, []byte("child"), 0600))
	must(t, src.push(t.Context(), task))
	must(t, dst.StartWorkspace(t.Context(), task.ID, task.Storage, nil))
	if restored, err := dst.load(task.ID); err != nil || restored.ForkParent != task.ForkParent {
		t.Fatal(restored, err)
	}
	base, err := os.Open(filepath.Join(dst.path(task.ID), "fork-base.tar.gz"))
	must(t, err)
	defer base.Close()
	checkpoint := t.TempDir()
	must(t, filetree.Unpack(base, checkpoint, workspace.FilesFormat))
	for path, want := range map[string]string{
		filepath.Join(checkpoint, "draft"):                   "checkpoint",
		filepath.Join(dst.path(task.ID), "workspace/draft"): "child",
	} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Fatalf("%s: %q %v", path, data, err)
		}
	}
}

func TestRelocateVenvKeepsOtherHardlink(t *testing.T) {
	work := t.TempDir()
	bin := filepath.Join(work, ".venv", "bin")
	must(t, os.MkdirAll(bin, 0700))
	script, alias := filepath.Join(bin, "tool"), filepath.Join(work, "original")
	const original = "#!/old/.venv/bin/python\n"
	must(t, os.WriteFile(script, []byte(original), 0750))
	must(t, os.Link(script, alias))
	must(t, relocateVenv(work, "/old", "/new"))
	for path, want := range map[string]string{alias: original, script: "#!/new/.venv/bin/python\n"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", path, got, err)
		}
	}
	must(t, os.WriteFile(alias, append([]byte(original), bytes.Repeat([]byte(" "), 8192)...), 0750))
	must(t, os.Truncate(alias, (1<<20)+1))
	must(t, os.Link(alias, filepath.Join(bin, "large")))
	if err := relocateVenv(work, "/old", "/new"); err == nil {
		t.Fatal("oversize launcher accepted")
	}
}

func TestExistingTaskKeepsOriginalRuntimeAndWorkspace(t *testing.T) {
	bundle := t.TempDir()
	dir := filepath.Join(bundle, "runtime")
	must(t, os.Mkdir(dir, 0755))
	lock := filepath.Join(dir, "sources.lock")
	must(t, os.WriteFile(lock, []byte("old runtime"), 0644))
	m, err := Open(bundle)
	must(t, err)
	const id = "0123456789abcdef01234567"
	taskDir := m.path(id)
	must(t, os.Mkdir(taskDir, 0700))
	data, err := json.Marshal(map[string]any{"id": id, "runtime": m.version, "state": "running", "storage": "local", "network": "none", "project": map[string]string{"tenant": "t", "owner": "u", "workspace_id": "draft"}})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(taskDir, "task.json"), data, 0600))
	if current, err := m.Running(id); err != nil || current.Workspace == nil || current.Workspace.Name != "draft" {
		t.Fatalf("old workspace: %+v %v", current, err)
	}
	must(t, os.WriteFile(lock, []byte("different runtime"), 0644))
	newer, err := Open(bundle)
	must(t, err)
	if _, err = newer.Running(id); err == nil {
		t.Fatal("accepted old task with a different runtime fingerprint")
	}
}
