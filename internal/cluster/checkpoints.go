package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/tracecontext"
)

const checkpointSchema = `
CREATE TABLE IF NOT EXISTS lksb_checkpoints (
 id text PRIMARY KEY,
 sandbox_id text NOT NULL REFERENCES lksb_tasks(id) ON DELETE CASCADE,
 tenant text NOT NULL,
 owner text NOT NULL,
 name text NOT NULL DEFAULT '',
 parent_checkpoint text NOT NULL DEFAULT '',
 generation text NOT NULL,
 memory_sha256 text NOT NULL DEFAULT '',
 state_sha256 text NOT NULL DEFAULT '',
 root_sha256 text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS lksb_checkpoints_sandbox ON lksb_checkpoints(sandbox_id, created_at DESC);
`

type Checkpoint struct {
	ID               string    `json:"id"`
	SandboxID        string    `json:"sandbox_id"`
	Tenant           string    `json:"tenant,omitempty"`
	Owner            string    `json:"owner,omitempty"`
	Name             string    `json:"name,omitempty"`
	ParentCheckpoint string    `json:"parent_checkpoint,omitempty"`
	Generation       string    `json:"generation"`
	MemorySHA256     string    `json:"memory_sha256,omitempty"`
	StateSHA256      string    `json:"state_sha256,omitempty"`
	RootSHA256       string    `json:"root_sha256,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

type checkpointStore interface {
	saveCheckpoint(context.Context, Checkpoint) error
	listCheckpoints(context.Context, Principal, string) ([]Checkpoint, error)
	getCheckpoint(context.Context, Principal, string, string) (Checkpoint, error)
}

func (s store) saveCheckpoint(ctx context.Context, cp Checkpoint) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO lksb_checkpoints(
		id,sandbox_id,tenant,owner,name,parent_checkpoint,generation,memory_sha256,state_sha256,root_sha256,created_at
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		cp.ID, cp.SandboxID, cp.Tenant, cp.Owner, cp.Name, cp.ParentCheckpoint, cp.Generation,
		cp.MemorySHA256, cp.StateSHA256, cp.RootSHA256, cp.CreatedAt)
	return err
}

func (s store) listCheckpoints(ctx context.Context, p Principal, sandboxID string) ([]Checkpoint, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,sandbox_id,tenant,owner,name,parent_checkpoint,generation,memory_sha256,state_sha256,root_sha256,created_at
		FROM lksb_checkpoints WHERE tenant=$1 AND owner=$2 AND sandbox_id=$3 ORDER BY created_at DESC LIMIT 100`, p.Tenant, p.Owner, sandboxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Checkpoint{}
	for rows.Next() {
		var cp Checkpoint
		if err := rows.Scan(&cp.ID, &cp.SandboxID, &cp.Tenant, &cp.Owner, &cp.Name, &cp.ParentCheckpoint, &cp.Generation, &cp.MemorySHA256, &cp.StateSHA256, &cp.RootSHA256, &cp.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, cp)
	}
	return out, rows.Err()
}

func (s store) getCheckpoint(ctx context.Context, p Principal, sandboxID, cpID string) (Checkpoint, error) {
	var cp Checkpoint
	err := s.db.QueryRowContext(ctx, `SELECT id,sandbox_id,tenant,owner,name,parent_checkpoint,generation,memory_sha256,state_sha256,root_sha256,created_at
		FROM lksb_checkpoints WHERE tenant=$1 AND owner=$2 AND sandbox_id=$3 AND id=$4`, p.Tenant, p.Owner, sandboxID, cpID).Scan(
		&cp.ID, &cp.SandboxID, &cp.Tenant, &cp.Owner, &cp.Name, &cp.ParentCheckpoint, &cp.Generation, &cp.MemorySHA256, &cp.StateSHA256, &cp.RootSHA256, &cp.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return cp, taskProblem(missing, "checkpoint not found")
	}
	return cp, err
}

func (s *server) createCheckpoint(w http.ResponseWriter, r *http.Request, p Principal) error {
	ctx, id := r.Context(), r.PathValue("id")
	release, ok := s.locks.Enter(ctx, id, true)
	if !ok {
		return ctx.Err()
	}
	defer release()
	t, err := s.store.owned(ctx, p, id)
	if err != nil {
		return err
	}
	var req struct {
		Name string `json:"name"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil {
		return problem(400, "invalid checkpoint request")
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if decode(bytes.NewReader(raw), &req) != nil {
			return problem(400, "invalid checkpoint request")
		}
	}
	if len(req.Name) > 64 || strings.ContainsAny(req.Name, "/\x00\n\r") {
		return problem(400, "invalid checkpoint name")
	}
	if t.Deleting || t.Spec.Kind != "session" || t.Spec.backend() != driver.MicroVM || t.State != taskstate.Running {
		return conflict(t.State)
	}
	offer, err := s.taskOffer(ctx, t)
	if err != nil {
		return err
	}
	if !offer.MemorySnapshot {
		return problem(409, "worker does not offer memory snapshots")
	}
	cpID, err := taskid.New()
	if err != nil {
		return err
	}
	client := s.clients[t.Node]
	if client == nil {
		return problem(503, "worker unavailable")
	}
	var out observation
	if err := post(tracecontext.With(ctx, t.traceparent), client, s.cfg.Workers[t.Node]+"/internal/command",
		command{Op: opCheckpoint, Task: t, CheckpointID: cpID, CheckpointName: req.Name}, &out); err != nil {
		return err
	}
	if out.Error != "" || out.Checkpoint == nil {
		return problem(409, out.Error)
	}
	cp := *out.Checkpoint
	cp.ID = cpID
	cp.SandboxID = t.ID
	cp.Tenant = p.Tenant
	cp.Owner = p.Owner
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	st, ok := s.store.(checkpointStore)
	if !ok {
		return problem(503, "checkpoint store unavailable")
	}
	if err := st.saveCheckpoint(ctx, cp); err != nil {
		return err
	}
	jsonReply(w, http.StatusCreated, cp)
	return nil
}

func (s *server) listCheckpoints(w http.ResponseWriter, r *http.Request, p Principal) error {
	ctx, id := r.Context(), r.PathValue("id")
	if _, err := s.store.owned(ctx, p, id); err != nil {
		return err
	}
	st, ok := s.store.(checkpointStore)
	if !ok {
		return problem(503, "checkpoint store unavailable")
	}
	list, err := st.listCheckpoints(ctx, p, id)
	if err != nil {
		return err
	}
	jsonReply(w, http.StatusOK, list)
	return nil
}

func (s *server) rewindSandbox(w http.ResponseWriter, r *http.Request, p Principal) error {
	ctx, id := r.Context(), r.PathValue("id")
	release, ok := s.locks.Enter(ctx, id, true)
	if !ok {
		return ctx.Err()
	}
	defer release()
	t, err := s.store.owned(ctx, p, id)
	if err != nil {
		return err
	}
	var req struct {
		CheckpointID string `json:"checkpoint_id"`
	}
	if err := decode(http.MaxBytesReader(w, r.Body, 4096), &req); err != nil || !taskid.Valid(req.CheckpointID) {
		return problem(400, "valid checkpoint_id is required")
	}
	if t.Deleting || t.Spec.Kind != "session" || t.Spec.backend() != driver.MicroVM {
		return conflict(t.State)
	}
	if t.State != taskstate.Running && t.State != taskstate.Paused && t.State != taskstate.Stopped {
		return conflict(t.State)
	}
	st, ok := s.store.(checkpointStore)
	if !ok {
		return problem(503, "checkpoint store unavailable")
	}
	if _, err := st.getCheckpoint(ctx, p, id, req.CheckpointID); err != nil {
		return err
	}
	offer, err := s.taskOffer(ctx, t)
	if err != nil {
		return err
	}
	if !offer.MemorySnapshot {
		return problem(409, "worker does not offer memory snapshots")
	}
	client := s.clients[t.Node]
	if client == nil {
		return problem(503, "worker unavailable")
	}
	var out observation
	if err := post(tracecontext.With(ctx, t.traceparent), client, s.cfg.Workers[t.Node]+"/internal/command",
		command{Op: opRewind, Task: t, CheckpointID: req.CheckpointID}, &out); err != nil {
		return err
	}
	if out.Error != "" || out.State != taskstate.Running {
		return problem(409, out.Error)
	}
	t.ResumeMode = "memory"
	if t.State != taskstate.Running {
		if err := s.store.transition(ctx, t, taskstate.Running, ""); err != nil {
			return err
		}
		t.State = taskstate.Running
	}
	w.Header().Set("X-Basalt-Resume", "memory")
	return s.show(w, ctx, http.StatusOK, t)
}
