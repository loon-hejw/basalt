package cluster

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/lib/pq"
)

const checkpointSchema = `
CREATE TABLE IF NOT EXISTS lksb_checkpoints (
 id text PRIMARY KEY, sandbox_id text NOT NULL REFERENCES lksb_tasks(id) ON DELETE CASCADE,
 tenant text NOT NULL, owner text NOT NULL, name text NOT NULL DEFAULT '',
 parent_checkpoint text NOT NULL DEFAULT '', generation text NOT NULL,
 memory_sha256 text NOT NULL DEFAULT '', state_sha256 text NOT NULL DEFAULT '', root_sha256 text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT now());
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

const checkpointCols = `id,sandbox_id,tenant,owner,name,parent_checkpoint,generation,memory_sha256,state_sha256,root_sha256,created_at`

func scanCheckpoint(row scanner) (Checkpoint, error) {
	var cp Checkpoint
	return cp, row.Scan(&cp.ID, &cp.SandboxID, &cp.Tenant, &cp.Owner, &cp.Name, &cp.ParentCheckpoint, &cp.Generation, &cp.MemorySHA256, &cp.StateSHA256, &cp.RootSHA256, &cp.CreatedAt)
}

func (s store) saveCheckpoint(ctx context.Context, cp Checkpoint) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO lksb_checkpoints(`+checkpointCols+`) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		cp.ID, cp.SandboxID, cp.Tenant, cp.Owner, cp.Name, cp.ParentCheckpoint, cp.Generation, cp.MemorySHA256, cp.StateSHA256, cp.RootSHA256, cp.CreatedAt)
	return err
}

func (s store) listCheckpoints(ctx context.Context, p Principal, sandboxID string) ([]Checkpoint, error) {
	return querySlice(ctx, s.db, `SELECT `+checkpointCols+` FROM lksb_checkpoints WHERE tenant=$1 AND owner=$2 AND sandbox_id=$3 ORDER BY created_at DESC LIMIT 100`,
		func(rows *sql.Rows) (Checkpoint, error) { return scanCheckpoint(rows) }, p.Tenant, p.Owner, sandboxID)
}

func (s store) getCheckpoint(ctx context.Context, p Principal, sandboxID, cpID string) (Checkpoint, error) {
	cp, err := scanCheckpoint(s.db.QueryRowContext(ctx, `SELECT `+checkpointCols+` FROM lksb_checkpoints WHERE tenant=$1 AND owner=$2 AND sandbox_id=$3 AND id=$4`, p.Tenant, p.Owner, sandboxID, cpID))
	return cp, notFoundErr(err, "checkpoint not found")
}

func (s *server) requireMemoryOffer(ctx context.Context, t Task) error {
	offer, err := s.taskOffer(ctx, t)
	if err != nil {
		return err
	}
	if !offer.MemorySnapshot {
		return problem(409, "worker does not offer memory snapshots")
	}
	return nil
}

func (s store) beginMemory(ctx context.Context, t Task, next string, fallback bool) (string, error) {
	targetNode := t.Node
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if next == taskstate.Resuming {
			if err := s.admitFor(ctx, tx, Principal{Tenant: t.Tenant, Owner: t.Owner}, false); err != nil {
				return err
			}
			if err := lockScope(ctx, tx, "node/"+t.Node); err != nil {
				return err
			}
			capacity, err := s.nodeHasCapacity(ctx, tx, t.Node, t.Spec.CPUs, t.Spec.Memory)
			if err != nil {
				return err
			}
			if !capacity && fallback && t.Spec.Storage == "nfs" {
				var alt string
				err = tx.QueryRowContext(ctx, `SELECT n.id FROM lksb_tasks q CROSS JOIN lksb_nodes n
					CROSS JOIN LATERAL (SELECT `+taskDriver+` AS name) d CROSS JOIN LATERAL (SELECT n.report->'backends'->d.name AS offer) capability CROSS JOIN `+nodeUsageSQL+`
					WHERE q.id=$1 AND n.id = ANY($2) AND n.id<>$3 AND n.seen>now()-$4*interval '1 second' AND `+eligibleWorker+` AND COALESCE((offer->>'memory_snapshot')::boolean,false)
					AND used.cpu + (q.spec->>'cpus')::numeric <= (n.report->>'allocatable_cpus')::int AND used.mem + (q.spec->>'memory_mib')::int <= (n.report->>'allocatable_memory_mib')::int AND used.starts < (n.report->>'start_slots')::int
					ORDER BY used.mem, n.id LIMIT 1`, t.ID, pq.Array(s.workers), t.Node, offlineAfter.Seconds()).Scan(&alt)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if alt != "" {
					if err := lockScope(ctx, tx, "node/"+alt); err != nil {
						return err
					}
					if capacity, err = s.nodeHasCapacity(ctx, tx, alt, t.Spec.CPUs, t.Spec.Memory); err != nil {
						return err
					}
					if capacity {
						targetNode = alt
					}
				}
			}
			if !capacity {
				return problem(409, "snapshot worker has no available capacity")
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE lksb_tasks SET state=$5,allow_disk_fallback=$6,node_id=$8,failure='',last_used=now() WHERE id=$1 AND tenant=$2 AND owner=$3 AND state=$4 AND node_id=$7 AND NOT deleting`,
			t.ID, t.Tenant, t.Owner, t.State, next, fallback, t.Node, targetNode)
		return expectOneRow(res, err, conflict(t.State))
	})
	return targetNode, err
}

func (s *server) memoryAction(op string) authorizedHandler {
	return func(w http.ResponseWriter, r *http.Request, p Principal) error {
		ctx, id := r.Context(), r.PathValue("id")
		return s.withOwnedLock(ctx, p, id, func(t Task) error {
			options, err := decodeOptionalBody[struct {
				AllowDiskFallback bool `json:"allow_disk_fallback"`
			}](w, r, 4096, op == opResume, "invalid snapshot options")
			if err != nil {
				return err
			}
			if t.Deleting || t.Spec.Kind != "session" || t.Spec.backend() != driver.MicroVM {
				return conflict(t.State)
			}
			source, pending, target := taskstate.Running, taskstate.Pausing, taskstate.Paused
			if op == opResume {
				source, pending, target = taskstate.Paused, taskstate.Resuming, taskstate.Running
			}
			if t.State != target {
				if err := s.requireMemoryOffer(ctx, t); err != nil {
					return err
				}
				switch t.State {
				case source:
					st, err := s.pgStore()
					if err != nil {
						return err
					}
					node, err := st.beginMemory(ctx, t, pending, options.AllowDiskFallback)
					if err != nil {
						return err
					}
					t.State, t.AllowDiskFallback, t.Node = pending, options.AllowDiskFallback, node
					s.notify()
				case pending:
				default:
					return conflict(t.State)
				}
				if err := s.reconcileMemory(ctx, t); err != nil {
					return err
				}
				if t, err = s.store.owned(ctx, p, id); err != nil {
					return err
				}
			}
			if op == opResume {
				if t.ResumeMode != "disk" && t.ResumeMode != "memory" {
					return conflict(t.State)
				}
				w.Header().Set("X-Basalt-Resume", t.ResumeMode)
			}
			return s.show(w, ctx, 200, t)
		})
	}
}

func (s *server) reconcileMemory(ctx context.Context, t Task) error {
	op, source, target := opPause, taskstate.Running, taskstate.Paused
	if t.State == taskstate.Resuming {
		op, source, target = opResume, taskstate.Paused, taskstate.Running
	}
	out, err := s.rpc(ctx, t, op, rpc.Request{})
	if err != nil {
		return err
	}
	if out.Error == "" && out.State == target {
		if op == opResume && out.ResumeMode != "memory" && out.ResumeMode != "disk" {
			return errors.New("worker returned no resume receipt")
		}
		t.ResumeMode = out.ResumeMode
		return s.store.transition(ctx, t, target, "")
	}
	if out.Error != "" && (out.State == source || out.State == taskstate.Faulted) {
		next := source
		if out.State == taskstate.Faulted {
			next = taskstate.Recovery
		}
		if err := s.store.transition(ctx, t, next, out.Error); err != nil {
			return err
		}
		return problem(409, out.Error)
	}
	return problem(503, "awaiting snapshot worker receipt")
}

func (s *server) createCheckpoint(w http.ResponseWriter, r *http.Request, p Principal) error {
	ctx, id := r.Context(), r.PathValue("id")
	return s.withOwnedLock(ctx, p, id, func(t Task) error {
		req, err := decodeOptionalBody[struct {
			Name string `json:"name"`
		}](w, r, 4096, true, "invalid checkpoint request")
		if err != nil {
			return err
		}
		if len(req.Name) > 64 || strings.ContainsAny(req.Name, "/\x00\n\r") {
			return problem(400, "invalid checkpoint name")
		}
		if t.Deleting || t.Spec.Kind != "session" || t.Spec.backend() != driver.MicroVM || t.State != taskstate.Running {
			return conflict(t.State)
		}
		if err := s.requireMemoryOffer(ctx, t); err != nil {
			return err
		}
		cpID, err := taskid.New()
		if err != nil {
			return err
		}
		out, err := s.sendCommand(ctx, command{Op: opCheckpoint, Task: t, CheckpointID: cpID, CheckpointName: req.Name})
		if err != nil {
			return err
		}
		if out.Error != "" || out.Checkpoint == nil {
			return problem(409, out.Error)
		}
		cp := *out.Checkpoint
		cp.ID, cp.SandboxID, cp.Tenant, cp.Owner = cpID, t.ID, p.Tenant, p.Owner
		if cp.CreatedAt.IsZero() {
			cp.CreatedAt = time.Now().UTC()
		}
		st, err := s.pgStore()
		if err != nil {
			return err
		}
		if err := st.saveCheckpoint(ctx, cp); err != nil {
			return err
		}
		jsonReply(w, http.StatusCreated, cp)
		return nil
	})
}

func (s *server) listCheckpoints(w http.ResponseWriter, r *http.Request, p Principal) error {
	ctx, id := r.Context(), r.PathValue("id")
	if _, err := s.store.owned(ctx, p, id); err != nil {
		return err
	}
	st, err := s.pgStore()
	if err != nil {
		return err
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
	return s.withOwnedLock(ctx, p, id, func(t Task) error {
		req, err := decodeBody[struct {
			CheckpointID string `json:"checkpoint_id"`
		}](w, r, 4096, "valid checkpoint_id is required")
		if err != nil || !taskid.Valid(req.CheckpointID) {
			return problem(400, "valid checkpoint_id is required")
		}
		if t.Deleting || t.Spec.Kind != "session" || t.Spec.backend() != driver.MicroVM ||
			(t.State != taskstate.Running && t.State != taskstate.Paused && t.State != taskstate.Stopped) {
			return conflict(t.State)
		}
		st, err := s.pgStore()
		if err != nil {
			return err
		}
		if _, err := st.getCheckpoint(ctx, p, id, req.CheckpointID); err != nil {
			return err
		}
		if err := s.requireMemoryOffer(ctx, t); err != nil {
			return err
		}
		out, err := s.sendCommand(ctx, command{Op: opRewind, Task: t, CheckpointID: req.CheckpointID})
		if err != nil {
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
	})
}
