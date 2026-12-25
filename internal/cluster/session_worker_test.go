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

func TestSessionWorkerRetriesPendingSyncAndDiscardsOnlyPrivateArchive(t *testing.T) {
	ctx, bundle, shared := t.Context(), t.TempDir(), t.TempDir()
	must(t, os.Mkdir(filepath.Join(bundle, "runtime"), 0700))
	must(t, os.WriteFile(filepath.Join(bundle, "runtime", "sources.lock"), []byte("test"), 0600))
	must(t, storage.WriteJSON(filepath.Join(bundle, "config.json"), map[string]any{"storage": map[string]snapshot.Profile{"shared": {Directory: shared}}}, 0700, 0600))
	m := mustVal(session.Open(bundle))(t)
	w, key := sessionWorker{b: native.New(m)}, mustVal(id.New())(t)
	task := Task{ID: key, Tenant: "team", Owner: "user", Spec: Spec{Driver: driver.Native, Storage: "shared", Workspace: "project"}}
	must(t, task.Spec.normalize(Principal{Tenant: task.Tenant, Owner: task.Owner}))
	spec, dir := task.workload(), filepath.Dir(m.TaskFile(key))
	must(t, os.MkdirAll(filepath.Join(dir, "view"), 0700))
	must(t, os.WriteFile(filepath.Join(dir, "lock"), nil, 0600))
	local := session.Task{ID: key, State: "sync-pending", Storage: spec.Storage, Runtime: m.RuntimeVersion(), Network: "none", Workspace: spec.Workspace, Workload: &session.Workload{Spec: spec}}
	must(t, storage.WriteJSON(m.TaskFile(key), local, 0700, 0600))
	call := func(op, state string) {
		t.Helper()
		res := w.apply(ctx, command{Op: op, Task: task})
		check(t, res.Error == "" && res.State == state, op, res)
	}
	call(opStop, "stopped")
	backend := mustVal((snapshot.Profile{Directory: shared}).Open(ctx))(t)
	project := mustVal(snapshot.ForWorkspace(backend, workspace.Ref{Tenant: task.Tenant, Owner: task.Owner, Name: "project"}))(t)
	private := mustVal(project.Under("sessions"))(t)
	mustVal(private.Download(ctx, key))(t).Close()
	revision := mustVal(os.CreateTemp(t.TempDir(), "revision"))(t)
	defer revision.Close()
	must(t, project.Upload(ctx, key, revision))
	must(t, os.Symlink("/outside", filepath.Join(dir, "view", "invalid-link")))
	local.State = "running"
	must(t, storage.WriteJSON(m.TaskFile(key), local, 0700, 0600))
	res := w.apply(ctx, command{Op: opStop, Task: task})
	check(t, res.State == "sync-pending" && res.Error != "", "unexpected normal stop:", res)
	task.Deleting = true
	for _, step := range [][2]string{{opStop, "stopped"}, {opDiscard, "stopped"}, {opRemove, "absent"}, {opDiscard, "absent"}, {opDiscard, "absent"}} {
		call(step[0], step[1])
	}
	_, err := private.Download(ctx, key)
	check(t, errors.Is(err, os.ErrNotExist), "private snapshot survived", err)
	mustVal(project.Download(ctx, key))(t).Close()
}
