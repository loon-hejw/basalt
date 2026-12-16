package cluster

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/tracecontext"
	"github.com/lib/pq"
)

const forkState = "forking"
const forkSchema = `
ALTER TABLE lksb_tasks ADD COLUMN IF NOT EXISTS fork_parent text NOT NULL DEFAULT '';
ALTER TABLE lksb_tasks ADD COLUMN IF NOT EXISTS expires_at timestamptz;
CREATE INDEX IF NOT EXISTS lksb_tasks_expiry ON lksb_tasks(expires_at) WHERE expires_at IS NOT NULL AND NOT deleting;
CREATE INDEX IF NOT EXISTS lksb_tasks_fork_parent ON lksb_tasks(fork_parent) WHERE fork_parent<>'';
CREATE TABLE IF NOT EXISTS lksb_fork_batches (
 tenant text NOT NULL, owner text NOT NULL, request_key text NOT NULL, parent text NOT NULL REFERENCES lksb_tasks(id),
 children text[] NOT NULL, PRIMARY KEY(tenant,owner,request_key)
);
ALTER TABLE lksb_fork_batches ADD COLUMN IF NOT EXISTS checkpoint_id text NOT NULL DEFAULT '';
ALTER TABLE lksb_fork_batches ADD COLUMN IF NOT EXISTS fork_mode text NOT NULL DEFAULT 'disk';
WITH RECURSIVE expiry(id, deadline) AS (
 SELECT sandbox_id,expires_at FROM lksb_sandbox_claims WHERE expires_at IS NOT NULL
 UNION ALL SELECT t.id,e.deadline FROM lksb_tasks t JOIN expiry e ON t.fork_parent=e.id
)
UPDATE lksb_tasks t SET expires_at=e.deadline FROM expiry e WHERE t.id=e.id AND t.expires_at IS DISTINCT FROM e.deadline;
`

type forkStore interface {
	reserveFork(context.Context, Principal, string, string, int) ([]string, error)
	forkChildren(context.Context, string) ([]string, error)
	existingFork(context.Context, Principal, string, string, int) ([]string, error)
	pendingFork(context.Context, string) (bool, error)
}

type forkQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func lookupFork(ctx context.Context, db forkQuery, p Principal, parent, key string, count int) ([]string, error) {
	var prior string
	var children []string
	err := db.QueryRowContext(ctx, "SELECT parent,children FROM lksb_fork_batches WHERE tenant=$1 AND owner=$2 AND request_key=$3", p.Tenant, p.Owner, key).Scan(&prior, pq.Array(&children))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err == nil && (prior != parent || len(children) != count) {
		return nil, taskProblem(unavailable, "fork idempotency key used with a different request")
	}
	return children, err
}

func (s store) existingFork(ctx context.Context, p Principal, parent, key string, count int) ([]string, error) {
	return lookupFork(ctx, s.db, p, parent, key, count)
}

func (s store) pendingFork(ctx context.Context, parent string) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM lksb_tasks WHERE fork_parent=$1 AND state=$2)", parent, forkState).Scan(&pending)
	return pending, err
}

func (s store) reserveFork(ctx context.Context, p Principal, parent, key string, count int) ([]string, error) {
	tx, err := transaction(ctx, s.db)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = lockScope(ctx, tx, "tenant/"+p.Tenant); err != nil {
		return nil, err
	}
	children, err := lookupFork(ctx, tx, p, parent, key, count)
	if err != nil || children != nil {
		return children, err
	}
	t, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM lksb_tasks WHERE id=$1 AND tenant=$2 AND owner=$3 FOR UPDATE", parent, p.Tenant, p.Owner))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, taskProblem(missing, "sandbox not found")
	}
	if err != nil {
		return nil, err
	}
	if t.Spec.Kind != "session" || t.State != taskstate.Running || t.Deleting {
		return nil, conflict(t.State)
	}
	if err = lockScope(ctx, tx, "node/"+t.Node); err != nil {
		return nil, err
	}
	var cpu float64
	var memory int
	var capable bool
	err = tx.QueryRowContext(ctx, `SELECT COALESCE((n.report->'backends'->$2->>'fork')::boolean,false),
	(n.report->>'allocatable_cpus')::numeric-COALESCE(sum((t.spec->>'cpus')::numeric),0),
	(n.report->>'allocatable_memory_mib')::int-COALESCE(sum((t.spec->>'memory_mib')::int),0)
	FROM lksb_nodes n LEFT JOIN lksb_tasks t ON t.node_id=n.id AND t.state IN `+reserved+`
	WHERE n.id=$1 AND n.seen>now()-$3*interval '1 second' GROUP BY n.id`, t.Node, t.Spec.backend(), offlineAfter.Seconds()).Scan(&capable, &cpu, &memory)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !capable {
		return nil, taskProblem(unavailable, "worker does not currently offer fork")
	}
	if err != nil {
		return nil, err
	}
	if cpu < float64(count)*t.Spec.CPUs || memory < count*t.Spec.Memory {
		return nil, taskProblem(quota, "insufficient CPU or memory for fork children on parent worker")
	}
	spec, err := json.Marshal(t.Spec)
	if err != nil {
		return nil, err
	}
	for range count {
		if err = s.admitFor(ctx, tx, p, false); err != nil {
			return nil, err
		}
		id, err := taskid.New()
		if err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO lksb_tasks(id,tenant,owner,request_key,spec,state,node_id,arch,kernel,template,placed,fork_parent,expires_at,traceparent)
		 VALUES($1,$2,$3,$4,$5,'forking',$6,$7,$8,$9,now(),$10,(SELECT expires_at FROM lksb_tasks WHERE id=$10),$11)`, id, p.Tenant, p.Owner, "fork-"+id, string(spec), t.Node, t.Arch, t.Kernel, t.Template, parent, tracecontext.Value(ctx))
		if err != nil {
			return nil, err
		}
		if t.Spec.backend() != driver.MicroVM {
			if _, err = tx.ExecContext(ctx, "INSERT INTO lksb_task_holders VALUES($1,$2)", id, t.Node); err != nil {
				return nil, err
			}
		}
		children = append(children, id)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO lksb_fork_batches VALUES($1,$2,$3,$4,$5)`, p.Tenant, p.Owner, key, parent, pq.Array(children)); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE lksb_tasks SET last_used=now() WHERE id=$1`, parent); err != nil {
		return nil, err
	}
	return children, tx.Commit()
}

func (s store) forkChildren(ctx context.Context, child string) ([]string, error) {
	var ids []string
	err := s.db.QueryRowContext(ctx, "SELECT children FROM lksb_fork_batches WHERE $1=ANY(children)", child).Scan(pq.Array(&ids))
	return ids, err
}

func (s *server) forkSandbox(w http.ResponseWriter, r *http.Request, p Principal) error {
	if !p.allows(permissionExecute) {
		return problem(403, "execute permission required for fork")
	}
	id := r.PathValue("id")
	if !taskid.Valid(id) {
		return problem(400, "invalid sandbox ID")
	}
	key := r.Header.Get("Idempotency-Key")
	if key == "" || len(key) > 128 {
		return problem(400, "provide an Idempotency-Key of 1..128 bytes")
	}
	var args struct {
		Count          int    `json:"count"`
		FromCheckpoint string `json:"from_checkpoint"`
		Mode           string `json:"mode"`
	}
	args.Count = 1
	if r.ContentLength != 0 {
		if err := decode(http.MaxBytesReader(w, r.Body, 4096), &args); err != nil {
			return problem(400, "invalid fork request")
		}
	}
	if args.Count < 1 || args.Count > 32 {
		return problem(400, "fork count must be 1..32")
	}
	if args.Mode != "" && args.Mode != "disk" && args.Mode != "memory" {
		return problem(400, "fork mode must be disk or memory")
	}
	if args.Mode == "memory" && !taskid.Valid(args.FromCheckpoint) {
		return problem(400, "memory fork requires a valid from_checkpoint ID")
	}
	if args.FromCheckpoint != "" {
		if !taskid.Valid(args.FromCheckpoint) {
			return problem(400, "invalid from_checkpoint ID")
		}
		if args.Mode == "" {
			args.Mode = "memory"
		}
	}
	st, ok := s.store.(forkStore)
	if !ok {
		return problem(503, "fork store unavailable")
	}
	ctx := r.Context()
	unlock, ok := s.locks.Enter(ctx, id, true)
	if !ok {
		return ctx.Err()
	}
	defer unlock()
	ids, err := st.existingFork(ctx, p, id, key, args.Count)
	if err == nil && ids == nil {
		t, e := s.store.owned(ctx, p, id)
		if e != nil {
			return e
		}
		offer, e := s.taskOffer(ctx, t)
		if e != nil {
			return e
		}
		if args.Mode == "memory" {
			if !offer.MemorySnapshot {
				return problem(409, "worker does not offer memory snapshots")
			}
			cpStore, ok := s.store.(checkpointStore)
			if !ok {
				return problem(503, "checkpoint store unavailable")
			}
			if _, e := cpStore.getCheckpoint(ctx, p, id, args.FromCheckpoint); e != nil {
				return e
			}
		}
		if offer.Processes && t.State == taskstate.Running && args.Mode != "memory" {
			probe, e := s.rpc(ctx, t, opCall, rpc.Request{Op: rpc.OpProcessCapabilities})
			if e != nil {
				return problem(503, "worker capability probe unavailable")
			}
			if probe.Result != nil && probe.Result.Stdout == rpc.ProcessCapability {
				out, e := s.rpc(ctx, t, opCall, rpc.Request{Op: rpc.OpProcessList})
				if e != nil || out.Result == nil || out.Error != "" {
					return problem(503, "worker process list unavailable")
				}
				if e = rpc.CheckIdleProcesses(*out.Result); e != nil {
					return problem(409, e.Error())
				}
			}
		}
		ids, err = st.reserveFork(ctx, p, id, key, args.Count)
		if err == nil && args.FromCheckpoint != "" {
			if dbStore, ok := s.store.(store); ok && dbStore.db != nil {
				_, err = dbStore.db.ExecContext(ctx, "UPDATE lksb_fork_batches SET checkpoint_id=$4,fork_mode=$5 WHERE tenant=$1 AND owner=$2 AND request_key=$3", p.Tenant, p.Owner, key, args.FromCheckpoint, args.Mode)
			}
		}
	}
	if err != nil {
		return err
	}
	jsonReply(w, http.StatusAccepted, struct {
		Children []string `json:"children"`
	}{ids})
	return nil
}

func (s *server) reconcileFork(ctx context.Context, child Task) error {
	release, ok := s.locks.Enter(ctx, child.ForkParent, false)
	if !ok {
		return nil
	}
	defer release()
	// Another sibling can finish the whole batch between the due scan and this gate.
	child, err := s.store.task(ctx, child.ID)
	if err != nil || child.State != forkState {
		return err
	}
	ids, err := s.store.(forkStore).forkChildren(ctx, child.ID)
	if err != nil {
		return err
	}
	p, err := s.store.task(ctx, child.ForkParent)
	if err != nil {
		return err
	}
	var out observation
	if p.State != taskstate.Running || p.Deleting || p.Node != child.Node {
		out.Error = "fork source is no longer running on the assigned worker"
	} else {
		client := s.clients[p.Node]
		if client == nil {
			return errors.New("fork worker is not registered")
		}
		var cpID, forkMode string
		if dbStore, ok := s.store.(store); ok && dbStore.db != nil {
			_ = dbStore.db.QueryRowContext(ctx, "SELECT checkpoint_id,fork_mode FROM lksb_fork_batches WHERE $1 = ANY(children) LIMIT 1", child.ID).Scan(&cpID, &forkMode)
		}
		forkCtx := tracecontext.With(ctx, child.traceparent)
		err = post(forkCtx, client, s.cfg.Workers[p.Node]+"/internal/command", command{Op: "fork", Task: p, Children: ids, CheckpointID: cpID, ForkMode: forkMode}, &out)
		if err != nil {
			return err
		} // Retry the same reserved IDs after transport loss.
	}
	for _, id := range ids {
		t, err := s.store.task(ctx, id)
		if err != nil {
			return err
		}
		if t.State != forkState {
			continue
		}
		state := taskstate.Running
		if out.Error != "" {
			o, e := s.rpc(ctx, t, opStatus, rpc.Request{})
			if e != nil {
				return e
			}
			switch o.State {
			case taskstate.Absent:
				state = taskstate.Failed
			case taskstate.Running, taskstate.Stopped:
				state = o.State
			default:
				state = taskstate.Recovery
			}
		}
		if err = s.finishForkChild(ctx, t, state, out.Error); err != nil {
			return err
		}
	}
	return nil
}

func (s *server) finishForkChild(ctx context.Context, t Task, observed, failure string) error {
	node, parent := t.Node, t.ForkParent
	for t.State == forkState && t.Node == node && t.ForkParent == parent {
		t.Provisioned = observed != taskstate.Failed
		next := observed
		if t.Deleting {
			switch observed {
			case taskstate.Failed:
				next = taskstate.Deleted
			case taskstate.Stopped:
				next = taskstate.Removing
			case taskstate.Running:
				next = taskstate.Stopping
			}
		}
		reason := ""
		if next == taskstate.Failed || next == taskstate.Recovery {
			reason = failure
		}
		if !t.Provisioned && t.Spec.backend() != driver.MicroVM {
			if err := s.store.ackCleanup(ctx, t.ID, node, opRemove); err != nil {
				return err
			}
		}
		err := s.store.transition(ctx, t, next, reason)
		if !errors.Is(err, errAssignmentChanged) {
			return err
		}
		// DELETE can change a sibling after status was observed. Reapply just
		// that observation to its current assignment, without another fork RPC.
		t, err = s.store.task(ctx, t.ID)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *server) mergeSandbox(w http.ResponseWriter, r *http.Request, p Principal) error {
	if !p.allows(permissionExecute) {
		return problem(403, "execute permission required for merge")
	}
	ctx := r.Context()
	child, err := s.store.owned(ctx, p, r.PathValue("id"))
	if err != nil {
		return err
	}
	if !taskid.Valid(child.ForkParent) {
		return problem(409, "sandbox has no fork parent")
	}
	ids := []string{child.ID, child.ForkParent}
	slices.Sort(ids)
	for _, id := range ids {
		release, ok := s.locks.Enter(ctx, id, true)
		if !ok {
			return ctx.Err()
		}
		defer release()
	}
	child, err = s.store.owned(ctx, p, child.ID)
	if err != nil {
		return err
	}
	parent, err := s.store.owned(ctx, p, child.ForkParent)
	if err != nil {
		return err
	}
	for _, t := range []Task{child, parent} {
		if t.State != taskstate.Running || t.Deleting {
			return conflict(t.State)
		}
		if err = s.availability(ctx, &t); err != nil {
			return err
		}
		if t.State == taskstate.Unknown {
			return problem(503, "worker unavailable")
		}
	}
	if parent.Node != child.Node {
		return s.mergeRemote(ctx, w, parent, child)
	}
	out, err := s.rpc(ctx, child, "merge", rpc.Request{})
	if err != nil {
		return err
	}
	if out.Error != "" || out.Result == nil || out.Result.Workspace == nil {
		if out.Error == rpc.ErrActiveProcesses.Error() {
			return problem(http.StatusConflict, out.Error)
		}
		return fmt.Errorf("merge: %s", out.Error)
	}
	status := http.StatusOK
	if out.Result.Workspace.Rejected() {
		status = http.StatusConflict
	}
	jsonReply(w, status, out.Result.Workspace)
	return nil
}
