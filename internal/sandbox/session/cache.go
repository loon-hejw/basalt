package session

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/rpc"
)

func (m *Manager) run(ctx context.Context, dir string, t Task, opts execution, r rpc.Request) (result rpc.Result, err error) {
	if t.Workload == nil || len(t.Workload.Spec.CacheMounts) == 0 || r.Op != rpc.OpExec {
		return m.runCommand(ctx, dir, t, opts, r)
	}
	ws := opts.workspace
	if ws == "" {
		ws = filepath.Join(dir, "workspace")
	}
	w := t.Workload
	cache, err := cachemount.AcquireMounted(ctx, filepath.Join(filepath.Dir(m.tasksDir), "dependency-caches"), w.Spec.CacheScope(m.version+"/"+filepath.Base(w.ImageRoot)), w.Spec.CacheMounts, cachemount.FileDigest(ctx, ws, w.Spec.Policy.PermitsRead))
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, cache.Close()) }()
	opts.caches = cache.Entries
	result, err = m.runCommand(ctx, dir, t, opts, r)
	if err == nil && result.ExitCode == 0 && !result.TimedOut {
		err = cache.Publish()
	}
	return result, err
}
