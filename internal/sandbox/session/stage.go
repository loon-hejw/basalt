package session

import (
	"context"
	"io"
	"net/http"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/sys/unix"
)

func (m *Manager) ServeStage(w http.ResponseWriter, r *http.Request, id string) {
	m.serveStage(w, r, id, "", 0)
}

func (m *Manager) ServeStageDelta(w http.ResponseWriter, r *http.Request, id string, store filetree.BlobStore, limit int64) {
	m.serveStage(w, r, id, store, limit)
}

func (m *Manager) serveStage(w http.ResponseWriter, r *http.Request, id string, store filetree.BlobStore, limit int64) {
	lease, err := m.lock(r.Context(), id, unix.LOCK_EX)
	if err != nil {
		http.Error(w, "unknown stage", 404)
		return
	}
	defer lease.Close()
	t, err := m.Running(id)
	if err != nil || t.Workload == nil || t.Workload.Spec.Mode != driver.ModeJob || t.Workload.Spec.Tenant == "" || t.Workload.Spec.Workspace != nil {
		http.Error(w, "stage unavailable", 409)
		return
	}
	if err := safefs.WorkspaceTarget(t.Workload.Spec.WorkingDir); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	dir := m.dataPath(id)
	ws := filepath.Join(dir, "workspace")
	if store != "" {
		rpc.ServeStageDelta(w, r, store, min(limit, int64(t.Workload.Spec.DiskGiB)<<30), ws, nil)
		return
	}
	handler := rpc.StageHandler{
		MaxBytes: int64(t.Workload.Spec.DiskGiB) << 30,
		Import: func(_ context.Context, rd io.Reader, limit int64) error {
			return rpc.ReplaceStageLimited(ws, rd, limit)
		},
		Export: func(_ context.Context, out io.Writer) error {
			return filetree.PackLimited(out, ws, rpc.StageFormat, nil, int64(t.Workload.Spec.DiskGiB)<<30)
		},
		Run: func(ctx context.Context, c rpc.StageCommand, stdout, stderr io.Writer) (int, error) {
			opts := execution{workdir: c.WorkingDir, env: c.Env, stdin: c.Stdin, stdout: stdout, stderr: stderr}
			if c.WorkspaceAt != "" {
				opts.workspace = ws
			}
			res, e := m.run(ctx, dir, t, opts, rpc.Request{Op: rpc.OpExec, Args: c.Args, Timeout: c.Timeout})
			if e != nil {
				return -1, e
			}
			if res.TimedOut {
				return 124, nil
			}
			return res.ExitCode, nil
		},
	}
	handler.ServeHTTP(w, r)
}
