package cluster

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/native"
	"github.com/hejw/basalt/internal/sandbox/session"
	"github.com/hejw/basalt/internal/snapshot"
	"github.com/hejw/basalt/internal/workspace"
)

// Populate a stopped task just as a previous worker process would leave it.
func TestSessionWorkerRetriesPendingSyncAndDiscardsOnlyPrivateArchive(t *testing.T) {
	ctx := t.Context()
	bundle, shared := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(bundle, "runtime"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "runtime", "sources.lock"), []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := storage.WriteJSON(filepath.Join(bundle, "config.json"), map[string]any{"storage": map[string]snapshot.Profile{"shared": {Directory: shared}}}, 0700, 0600); err != nil {
		t.Fatal(err)
	}
	m, err := session.Open(bundle)
	if err != nil {
		t.Fatal(err)
	}
	w := sessionWorker{b: native.New(m)}
	key, err := id.New()
	if err != nil {
		t.Fatal(err)
	}
	task := Task{ID: key, Tenant: "team", Owner: "user", Spec: Spec{Driver: driver.Native, Storage: "shared", Workspace: "project"}}
	if err = task.Spec.normalize(Principal{Tenant: task.Tenant, Owner: task.Owner}); err != nil {
		t.Fatal(err)
	}
	spec := task.workload()
	dir := filepath.Dir(m.TaskFile(key))
	if err = os.MkdirAll(filepath.Join(dir, "view"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	local := session.Task{ID: key, State: "sync-pending", Storage: spec.Storage, Runtime: m.RuntimeVersion(), Network: "none", Workspace: spec.Workspace, Workload: &session.Workload{Spec: spec}}
	if err = storage.WriteJSON(m.TaskFile(key), local, 0700, 0600); err != nil {
		t.Fatal(err)
	}
	call := func(op, state string) {
		t.Helper()
		res := w.apply(ctx, command{Op: op, Task: task})
		if res.Error != "" || res.State != state {
			t.Fatal(op, res)
		}
	}
	call(opStop, "stopped")
	backend, err := (snapshot.Profile{Directory: shared}).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	project, err := snapshot.ForWorkspace(backend, workspace.Ref{Tenant: task.Tenant, Owner: task.Owner, Name: "project"})
	if err != nil {
		t.Fatal(err)
	}
	private, err := project.Under("sessions")
	if err != nil {
		t.Fatal(err)
	}
	f, err := private.Download(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	// A published project revision lives in a separate namespace.
	revision, err := os.CreateTemp(t.TempDir(), "revision")
	if err != nil {
		t.Fatal(err)
	}
	defer revision.Close()
	if err = project.Upload(ctx, key, revision); err != nil {
		t.Fatal(err)
	}
	// Normal stop retains unsynced data. Explicit deletion can still retire a
	// private session whose workspace no longer has an archival representation.
	if err = os.Symlink("/outside", filepath.Join(dir, "view", "invalid-link")); err != nil {
		t.Fatal(err)
	}
	local.State = "running"
	if err = storage.WriteJSON(m.TaskFile(key), local, 0700, 0600); err != nil {
		t.Fatal(err)
	}
	if res := w.apply(ctx, command{Op: opStop, Task: task}); res.State != "sync-pending" || res.Error == "" {
		t.Fatalf("unexpected normal stop: %+v", res)
	}
	task.Deleting = true
	call(opStop, "stopped")
	call(opDiscard, "stopped")
	call(opRemove, "absent")
	call(opDiscard, "absent")
	call(opDiscard, "absent")
	if _, err := private.Download(ctx, key); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("private snapshot survived", err)
	}
	f, err = project.Download(ctx, key)
	if err != nil {
		t.Fatal("published revision lost", err)
	}
	f.Close()
}
