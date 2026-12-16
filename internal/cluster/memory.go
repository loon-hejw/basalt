package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"

	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/lib/pq"
)

// A memory checkpoint remains assigned to its original worker. Capacity is
// released while paused, so resume must reserve it under the placement lock.
// When allow_disk_fallback is set on shared NFS storage, resume may migrate
// to another eligible worker if the original worker is offline or full.
func (s store) beginMemory(ctx context.Context, t Task, next string, fallback bool) (string, error) {
	tx, err := transaction(ctx, s.db)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	targetNode := t.Node
	if next == taskstate.Resuming {
		if err := s.admitFor(ctx, tx, Principal{Tenant: t.Tenant, Owner: t.Owner}, false); err != nil {
			return "", err
		}
		if err := lockScope(ctx, tx, "node/"+t.Node); err != nil {
			return "", err
		}
		var capacity bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM lksb_nodes n
			CROSS JOIN LATERAL (
				SELECT COALESCE(sum((spec->>'cpus')::numeric),0) cpu,
					COALESCE(sum((spec->>'memory_mib')::int),0) mem,
					count(*) FILTER (WHERE state IN ('starting','resuming')) starts
				FROM lksb_tasks WHERE node_id=n.id AND state IN `+reserved+`
			) used
			WHERE n.id=$1 AND n.seen>now()-$2*interval '1 second'
			AND used.cpu+$3 <= (n.report->>'allocatable_cpus')::int
			AND used.mem+$4 <= (n.report->>'allocatable_memory_mib')::int
			AND used.starts < (n.report->>'start_slots')::int)`, t.Node, offlineAfter.Seconds(), t.Spec.CPUs, t.Spec.Memory).Scan(&capacity)
		if err != nil {
			return "", err
		}
		if !capacity && fallback && t.Spec.Storage == "nfs" {
			var alt string
			err = tx.QueryRowContext(ctx, `SELECT n.id
				FROM lksb_tasks q
				CROSS JOIN lksb_nodes n
				CROSS JOIN LATERAL (SELECT `+taskDriver+` AS name) d
				CROSS JOIN LATERAL (SELECT n.report->'backends'->d.name AS offer) capability
				CROSS JOIN LATERAL (
					SELECT COALESCE(sum((r.spec->>'cpus')::numeric),0) cpu,
						COALESCE(sum((r.spec->>'memory_mib')::int),0) mem,
						count(*) FILTER (WHERE r.state IN ('starting','resuming')) starts
					FROM lksb_tasks r WHERE r.node_id=n.id AND r.state IN `+reserved+`
				) used
				WHERE q.id=$1 AND n.id = ANY($2) AND n.id<>$3 AND n.seen>now()-$4*interval '1 second'
				AND `+eligibleWorker+`
				AND COALESCE((offer->>'memory_snapshot')::boolean,false)
				AND used.cpu + (q.spec->>'cpus')::numeric <= (n.report->>'allocatable_cpus')::int
				AND used.mem + (q.spec->>'memory_mib')::int <= (n.report->>'allocatable_memory_mib')::int
				AND used.starts < (n.report->>'start_slots')::int
				ORDER BY used.mem, n.id LIMIT 1`, t.ID, pq.Array(s.workers), t.Node, offlineAfter.Seconds()).Scan(&alt)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
			if alt != "" {
				if err := lockScope(ctx, tx, "node/"+alt); err != nil {
					return "", err
				}
				err = tx.QueryRowContext(ctx, `SELECT EXISTS (
					SELECT 1 FROM lksb_nodes n
					CROSS JOIN LATERAL (
						SELECT COALESCE(sum((spec->>'cpus')::numeric),0) cpu,
							COALESCE(sum((spec->>'memory_mib')::int),0) mem,
							count(*) FILTER (WHERE state IN ('starting','resuming')) starts
						FROM lksb_tasks WHERE node_id=n.id AND state IN `+reserved+`
					) used
					WHERE n.id=$1 AND n.seen>now()-$2*interval '1 second'
					AND used.cpu+$3 <= (n.report->>'allocatable_cpus')::int
					AND used.mem+$4 <= (n.report->>'allocatable_memory_mib')::int
					AND used.starts < (n.report->>'start_slots')::int)`, alt, offlineAfter.Seconds(), t.Spec.CPUs, t.Spec.Memory).Scan(&capacity)
				if err != nil {
					return "", err
				}
				if capacity {
					targetNode = alt
				}
			}
		}
		if !capacity {
			return "", problem(409, "snapshot worker has no available capacity")
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE lksb_tasks SET state=$5,allow_disk_fallback=$6,node_id=$8,failure='',last_used=now()
		WHERE id=$1 AND tenant=$2 AND owner=$3 AND state=$4 AND node_id=$7 AND NOT deleting`, t.ID, t.Tenant, t.Owner, t.State, next, fallback, t.Node, targetNode)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n != 1 {
		return "", conflict(t.State)
	}
	return targetNode, tx.Commit()
}

func (s *server) memoryAction(op string) authorizedHandler {
	return func(w http.ResponseWriter, r *http.Request, p Principal) error {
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
		var options struct {
			AllowDiskFallback bool `json:"allow_disk_fallback"`
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil {
			return problem(400, "invalid snapshot options")
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			if op != opResume || decode(bytes.NewReader(raw), &options) != nil {
				return problem(400, "invalid snapshot options")
			}
		}
		if t.Deleting || t.Spec.Kind != "session" || t.Spec.backend() != driver.MicroVM {
			return conflict(t.State)
		}
		source, pending, target := taskstate.Running, taskstate.Pausing, taskstate.Paused
		if op == opResume {
			source, pending, target = taskstate.Paused, taskstate.Resuming, taskstate.Running
		}
		if t.State != target {
			offer, err := s.taskOffer(ctx, t)
			if err != nil {
				return err
			}
			if !offer.MemorySnapshot {
				return problem(409, "worker does not offer memory snapshots")
			}
			switch t.State {
			case source:
				st, ok := s.store.(interface {
					beginMemory(context.Context, Task, string, bool) (string, error)
				})
				if !ok {
					return errors.New("snapshot storage unavailable")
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
			t, err = s.store.owned(ctx, p, id)
			if err != nil {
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
