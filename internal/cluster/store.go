package cluster

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/hejw/basalt/internal/tracecontext"
	"log/slog"
	"reflect"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/metering"
	"github.com/lib/pq"
)

const schema = baseSchema + poolSchema + forkSchema + checkpointSchema + notifySchema + metering.Schema
const baseSchema = `
CREATE TABLE IF NOT EXISTS lksb_nodes (
 id text PRIMARY KEY, seen timestamptz NOT NULL, report jsonb NOT NULL
);
CREATE TABLE IF NOT EXISTS lksb_turns (
 tenant text PRIMARY KEY, dispatched timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS lksb_tasks (
 id text PRIMARY KEY, tenant text NOT NULL, owner text NOT NULL, request_key text NOT NULL,
 spec jsonb NOT NULL, state text NOT NULL, recovery_from text NOT NULL DEFAULT '', node_id text NOT NULL DEFAULT '',
 arch text NOT NULL DEFAULT '', kernel text NOT NULL DEFAULT '', template text NOT NULL DEFAULT '',
 provisioned boolean NOT NULL DEFAULT false, deleting boolean NOT NULL DEFAULT false,
 failure text NOT NULL DEFAULT '', result bytea,
 created timestamptz NOT NULL DEFAULT now(), queued timestamptz NOT NULL DEFAULT now(),
 placed timestamptz, ready timestamptz, first_exec timestamptz,
 last_used timestamptz NOT NULL DEFAULT now(), disk_ms bigint NOT NULL DEFAULT 0, boot_ms bigint NOT NULL DEFAULT 0,
 UNIQUE(tenant,owner,request_key)
);
ALTER TABLE lksb_tasks ADD COLUMN IF NOT EXISTS stage_attempted boolean NOT NULL DEFAULT false;
ALTER TABLE lksb_tasks ADD COLUMN IF NOT EXISTS snapshot_discarded boolean NOT NULL DEFAULT false;
ALTER TABLE lksb_tasks ADD COLUMN IF NOT EXISTS traceparent text NOT NULL DEFAULT '';
ALTER TABLE lksb_tasks ADD COLUMN IF NOT EXISTS job_receipt boolean NOT NULL DEFAULT false;
ALTER TABLE lksb_tasks ADD COLUMN IF NOT EXISTS resume_mode text NOT NULL DEFAULT '';
ALTER TABLE lksb_tasks ADD COLUMN IF NOT EXISTS allow_disk_fallback boolean NOT NULL DEFAULT false;
CREATE TABLE IF NOT EXISTS lksb_task_holders (
 task_id text NOT NULL REFERENCES lksb_tasks(id), node_id text NOT NULL, PRIMARY KEY(task_id,node_id)
);
CREATE INDEX IF NOT EXISTS lksb_tasks_dispatch ON lksb_tasks(state,node_id,queued);
CREATE INDEX IF NOT EXISTS lksb_tasks_owner ON lksb_tasks(tenant,owner,created);
`

// One control service owns reconciliation for a schema.
func leader(ctx context.Context, db *sql.DB) (*sql.Conn, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var ok bool
	err = conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtext(current_database() || current_schema()), 19021)").Scan(&ok)
	if err != nil || !ok {
		conn.Close()
		if err == nil {
			err = errStandby
		}
		return nil, err
	}
	return conn, nil
}

func transaction(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	return db.BeginTx(ctx, nil)
}

// Lock each admission or capacity decision in the schema where its rows live.
func lockScope(ctx context.Context, tx *sql.Tx, scope string) error {
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext(current_database() || current_schema()), hashtext($1))", scope)
	return err
}

const reserved = `('forking','binding','starting','running','pausing','resuming','executing','stopping','recovery')`
const columns = `id,tenant,owner,spec,state,node_id,arch,kernel,template,provisioned,deleting,failure,result,
 created,queued,placed,ready,first_exec,disk_ms,boot_ms,recovery_from,fork_parent,resume_mode,allow_disk_fallback,job_receipt,traceparent`

type scanner interface{ Scan(...any) error }

func scanTask(row scanner) (Task, error) {
	var t Task
	var spec, result []byte
	err := row.Scan(&t.ID, &t.Tenant, &t.Owner, &spec, &t.State, &t.Node, &t.Arch, &t.Kernel, &t.Template, &t.Provisioned, &t.Deleting, &t.Failure, &result, &t.Created, &t.Queued, &t.Placed, &t.Ready, &t.FirstExec, &t.DiskMS, &t.BootMS, &t.RecoveryFrom, &t.ForkParent, &t.ResumeMode, &t.AllowDiskFallback, &t.JobReceipt, &t.traceparent)
	if err == nil {
		err = json.Unmarshal(spec, &t.Spec)
	}
	if err == nil && len(result) > 0 {
		err = json.Unmarshal(result, &t.Result)
	}
	return t, err
}

type store struct {
	changed func()
	db      *sql.DB
	limits  Limits
	workers []string
}

func (s store) admit(ctx context.Context, tx *sql.Tx, p Principal) error {
	return s.admitFor(ctx, tx, p, true)
}
func (s store) admitFor(ctx context.Context, tx *sql.Tx, p Principal, enqueue bool) error {
	if err := lockScope(ctx, tx, "tenant/"+p.Tenant); err != nil {
		return err
	}
	if enqueue {
		if err := lockScope(ctx, tx, "queue/admission"); err != nil {
			return err
		}
	}
	var tenant, owner, queued int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE tenant=$1),count(*) FILTER(WHERE tenant=$1 AND owner=$2),
	count(*) FILTER(WHERE state='queued' AND tenant<>'@basalt-warm-pool') FROM lksb_tasks WHERE state IN `+reserved+` OR state='queued'`, p.Tenant, p.Owner).Scan(&tenant, &owner, &queued)
	if err != nil {
		return err
	}
	if tenant >= s.limits.Tenant || owner >= s.limits.User {
		return taskProblem(quota, "concurrent sandbox quota reached")
	}
	if enqueue && queued >= s.limits.Queue {
		return taskProblem(quota, "sandbox queue is full")
	}
	return nil
}

func (s store) submit(ctx context.Context, p Principal, key string, spec Spec) (Task, error) {
	tx, err := transaction(ctx, s.db)
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()
	if err = lockScope(ctx, tx, "tenant/"+p.Tenant); err != nil {
		return Task{}, err
	}
	prev, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM lksb_tasks WHERE tenant=$1 AND owner=$2 AND request_key=$3", p.Tenant, p.Owner, key))
	if err == nil {
		if !reflect.DeepEqual(prev.Spec, spec) {
			return Task{}, taskProblem(unavailable, "idempotency key already used with a different request")
		}
		return prev, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Task{}, err
	}
	if err = s.admit(ctx, tx, p); err != nil {
		return Task{}, err
	}
	if spec.GPUs > 0 && s.limits.MaxGPUs > 0 {
		var usedGPUs int
		if err = tx.QueryRowContext(ctx, `SELECT COALESCE(sum(COALESCE((spec->>'gpus')::int,0)),0) FROM lksb_tasks WHERE tenant=$1 AND (state IN `+reserved+` OR state='queued')`, p.Tenant).Scan(&usedGPUs); err != nil {
			return Task{}, err
		}
		if usedGPUs+spec.GPUs > s.limits.MaxGPUs {
			return Task{}, taskProblem(quota, "tenant GPU quota reached")
		}
	}
	id, err := taskid.New()
	if err != nil {
		return Task{}, err
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return Task{}, err
	}
	t, err := scanTask(tx.QueryRowContext(ctx, `INSERT INTO lksb_tasks(id,tenant,owner,request_key,spec,state,traceparent)
	VALUES($1,$2,$3,$4,$5,'queued',$6) RETURNING `+columns, id, p.Tenant, p.Owner, key, string(b), tracecontext.Value(ctx)))
	if err != nil {
		return t, err
	}
	return t, tx.Commit()
}

func (s store) owned(ctx context.Context, p Principal, id string) (Task, error) {
	t, err := scanTask(s.db.QueryRowContext(ctx, "SELECT "+columns+" FROM lksb_tasks WHERE id=$1 AND tenant=$2 AND owner=$3", id, p.Tenant, p.Owner))
	if errors.Is(err, sql.ErrNoRows) {
		err = taskProblem(missing, "sandbox not found")
	}
	return t, err
}

func (s store) list(ctx context.Context, p Principal, after string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM lksb_tasks WHERE tenant=$1 AND owner=$2 AND state<>'deleted'
	AND ($3='' OR id>$3) ORDER BY id LIMIT 100`, p.Tenant, p.Owner, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s store) heartbeat(ctx context.Context, id string, r Report) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO lksb_nodes(id,seen,report) VALUES($1,clock_timestamp(),$2)
	ON CONFLICT(id) DO UPDATE SET seen=excluded.seen, report=excluded.report`, id, string(b))
	return err
}

func (s store) online(ctx context.Context, id string) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM lksb_nodes WHERE id=$1 AND seen>now()-$2*interval '1 second')", id, offlineAfter.Seconds()).Scan(&ok)
	return ok, err
}

// Placement and retirement must agree on the protocol, runtime and storage.
const eligibleWorker = `n.report->>'protocol'='2'
  AND (COALESCE(offer->>'isolation_mode','')<>'landlock' OR (COALESCE((q.spec->'policy'->>'allow_landlock')::boolean,false) AND q.spec->>'network'='none' AND COALESCE(q.spec->>'image','')='' AND NOT (q.spec ? 'cache_mounts')))
  AND (NOT COALESCE((q.spec->>'hard_disk_quota')::boolean,false) OR COALESCE((offer->>'hard_disk_quota')::boolean,false))
  AND (NOT COALESCE((q.spec->>'writable_root')::boolean,false) OR COALESCE((offer->>'writable_root')::boolean,false))
  AND (NOT COALESCE((q.spec->>'allow_package_install')::boolean,false) OR COALESCE((offer->>'package_install')::boolean,false))
  AND (q.spec->'policy' IS NULL OR COALESCE((offer->>'policy_v1')::boolean,false))
  AND (jsonb_array_length(COALESCE(q.spec->'policy'->'allow_preview_ports','[]'::jsonb))=0 OR COALESCE((offer->>'preview')::boolean,false))
  AND n.report->'drivers' ? d.name AND offer->'profiles' ? (q.spec->>'storage')
  AND (offer->>CASE WHEN COALESCE(q.spec->>'image','')='' THEN 'offline' ELSE 'oci' END)::boolean
  AND (jsonb_array_length(COALESCE(q.spec->'cache_mounts','[]'::jsonb))=0 OR COALESCE((offer->>'cache_mounts')::boolean,false))
  AND (q.tenant<>'@basalt-warm-pool' OR COALESCE((offer->>'warm_claims')::boolean,false))
  AND (q.spec->>'kind' <> 'stage' OR (offer->>'stages')::boolean)
  AND COALESCE(NULLIF(q.arch,''), q.spec->>'arch', n.report->>'arch') = n.report->>'arch'
  AND (d.name <> 'microvm' OR q.kernel='' OR q.kernel=n.report->>'kernel_sha256')
  AND (q.template='' OR q.template=offer->>'template')`

const taskDriver = `COALESCE(NULLIF(q.spec->>'driver',''),'microvm')`

const placementQuery = `
SELECT q.id, q.tenant, n.id,
       n.report->>'arch',
       CASE WHEN d.name='microvm' THEN n.report->>'kernel_sha256' ELSE '' END,
       offer->>'template'
FROM lksb_tasks q
LEFT JOIN lksb_turns turn ON turn.tenant = q.tenant
CROSS JOIN lksb_nodes n
CROSS JOIN LATERAL (SELECT ` + taskDriver + ` AS name) d
CROSS JOIN LATERAL (SELECT n.report->'backends'->d.name AS offer) capability
CROSS JOIN LATERAL (
    SELECT COALESCE(sum((r.spec->>'cpus')::numeric), 0) AS cpu,
           COALESCE(sum((r.spec->>'memory_mib')::int), 0) AS mem,
           COALESCE(sum(COALESCE((r.spec->>'gpus')::int, 0)), 0) AS gpus,
           count(*) FILTER (WHERE r.state IN ('starting','resuming')) AS starts
    FROM lksb_tasks r WHERE r.node_id = n.id AND r.state IN ` + reserved + `
) used
WHERE q.state = 'queued' AND n.id = ANY($1) AND n.seen > now() - $2 * interval '1 second'
  AND ` + eligibleWorker + `
  AND (NOT q.provisioned OR q.spec->>'storage'<>'local' OR n.id=q.node_id)
  AND used.cpu + (q.spec->>'cpus')::numeric <= (n.report->>'allocatable_cpus')::int
  AND used.mem + (q.spec->>'memory_mib')::int <= (n.report->>'allocatable_memory_mib')::int
  AND (COALESCE((q.spec->>'gpus')::int, 0) = 0 OR used.gpus + COALESCE((q.spec->>'gpus')::int, 0) <= COALESCE((n.report->>'allocatable_gpus')::int, 0))
  AND used.starts < (n.report->>'start_slots')::int
-- Rotate tenants, then choose their oldest eligible task. A clean resume
-- prefers another compatible node before comparing reserved memory.
ORDER BY (q.tenant='@basalt-warm-pool'), turn.dispatched NULLS FIRST, q.queued, q.id,
         (n.id = q.node_id) ASC, used.mem, n.id
LIMIT 1`

var errPlacementChanged = errors.New("placement changed while waiting for the worker")

func (s store) place(ctx context.Context) (bool, error) {
	for {
		placed, err := s.tryPlacement(ctx)
		if err != errPlacementChanged {
			return placed, err
		}
	}
}

func (s store) tryPlacement(ctx context.Context) (bool, error) {
	tx, err := transaction(ctx, s.db)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id, tenant, node, arch, kernel, template string
	err = tx.QueryRowContext(ctx, placementQuery, pq.Array(s.workers), offlineAfter.Seconds()).Scan(&id, &tenant, &node, &arch, &kernel, &template)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err = lockScope(ctx, tx, "node/"+node); err != nil {
		return false, err
	}
	var selectedNode string
	err = tx.QueryRowContext(ctx, placementQuery, pq.Array(s.workers), offlineAfter.Seconds()).Scan(&id, &tenant, &selectedNode, &arch, &kernel, &template)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if selectedNode != node {
		return false, errPlacementChanged
	}
	res, err := tx.ExecContext(ctx, `UPDATE lksb_tasks SET state='starting',node_id=$2,arch=$3,kernel=$4,template=$5,
	placed=clock_timestamp(),ready=NULL,first_exec=NULL,failure='' WHERE id=$1 AND state='queued'`, id, node, arch, kernel, template)
	if err != nil {
		return false, err
	}
	if n, e := res.RowsAffected(); e != nil {
		return false, e
	} else if n == 0 {
		return false, errPlacementChanged
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO lksb_task_holders(task_id,node_id)
	SELECT id,$2 FROM lksb_tasks WHERE id=$1 AND spec->>'driver' IN ('container','native')
	ON CONFLICT DO NOTHING`, id, node); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO lksb_turns VALUES($1,clock_timestamp())
	ON CONFLICT(tenant) DO UPDATE SET dispatched=excluded.dispatched`, tenant); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (s store) action(ctx context.Context, p Principal, id, op string) error {
	tx, err := transaction(ctx, s.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if op == opStart {
		if err = lockScope(ctx, tx, "tenant/"+p.Tenant); err != nil {
			return err
		}
	}
	t, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM lksb_tasks WHERE id=$1 AND tenant=$2 AND owner=$3 FOR UPDATE", id, p.Tenant, p.Owner))
	if errors.Is(err, sql.ErrNoRows) {
		return taskProblem(missing, "sandbox not found")
	}
	if err != nil {
		return err
	}
	next := t.State
	switch op {
	case opStart:
		if t.Spec.Kind != "session" || t.Deleting {
			return conflict(t.State)
		}
		switch t.State {
		case taskstate.Running, taskstate.Queued, taskstate.Starting:
			return nil
		case taskstate.Stopped:
			if err := s.admit(ctx, tx, p); err != nil {
				return err
			}
			next = taskstate.Queued
		default:
			return conflict(t.State)
		}
	case opStop:
		if t.Spec.Kind != "session" {
			return conflict(t.State)
		}
		switch t.State {
		case taskstate.Running:
			next = taskstate.Stopping
		case taskstate.Stopped, taskstate.Stopping:
			return nil
		default:
			return conflict(t.State)
		}
	case "delete":
		if t.Deleting || t.State == taskstate.Deleted {
			return nil
		}
		switch t.State {
		case taskstate.Running:
			next = taskstate.Stopping
		case taskstate.Queued, taskstate.Failed, taskstate.Completed:
			if t.Provisioned {
				next = taskstate.Removing
			} else {
				next = taskstate.Deleted
			}
		case taskstate.Stopped, taskstate.Paused:
			next = taskstate.Removing
		case forkState, bindingState, taskstate.Starting, taskstate.Pausing, taskstate.Resuming, taskstate.Stopping, taskstate.Executing, taskstate.Recovery, taskstate.Removing: // Reconciliation drains and retires the disk.
		default:
			return conflict(t.State)
		}
		t.Deleting = true
	default:
		return taskProblem(invalid, "unknown lifecycle operation")
	}
	_, err = tx.ExecContext(ctx, `UPDATE lksb_tasks SET state=$2,deleting=$3,result=CASE WHEN $2='deleted' THEN NULL ELSE result END,queued=CASE WHEN $2='queued' THEN now() ELSE queued END
	WHERE id=$1`, id, next, t.Deleting)
	if err != nil {
		return err
	}
	return tx.Commit()
}

var errAssignmentChanged = errors.New("sandbox assignment changed during reconciliation")

func (s store) transition(ctx context.Context, t Task, next, reason string) error {
	var result any
	if t.Result != nil {
		b, err := json.Marshal(t.Result)
		if err != nil {
			return err
		}
		result = b
	}
	update, err := s.db.ExecContext(ctx, `UPDATE lksb_tasks SET state=$4,failure=$5,provisioned=$6,result=CASE WHEN $4='deleted' THEN NULL ELSE COALESCE($7::bytea,result) END,
	job_receipt=CASE WHEN $4='executing' THEN $12 ELSE job_receipt END,
	resume_mode=CASE WHEN $4='running' AND state='resuming' THEN $11 WHEN $4 IN ('paused','stopped','deleted') THEN '' ELSE resume_mode END,
	recovery_from=CASE WHEN $4='recovery' THEN state ELSE '' END,
	disk_ms=$8,boot_ms=$9,ready=CASE WHEN (state IN ('starting','binding','forking') OR recovery_from='starting') AND $4='running' THEN now() ELSE ready END,last_used=now()
	WHERE id=$1 AND node_id=$2 AND state=$3 AND (state NOT IN ('binding','forking') OR deleting=$10)`, t.ID, t.Node, t.State, next, reason, t.Provisioned, result, t.DiskMS, t.BootMS, t.Deleting, t.ResumeMode, t.JobReceipt)
	if err == nil {
		var count int64
		count, err = update.RowsAffected()
		if err == nil && count != 1 {
			return errAssignmentChanged
		}
		if err == nil {
			if s.changed != nil {
				s.changed()
			}
			slog.InfoContext(ctx, "sandbox transition", "tenant", t.Tenant, "owner", t.Owner, "sandbox", t.ID, "node", t.Node, "from", t.State, "to", next)
		}
	}
	return err
}

// nextCleanup returns an empty operation only after every required receipt.
func (s store) nextCleanup(ctx context.Context, t Task) (node, op string, err error) {
	op = opRemove
	if t.Spec.backend() != "microvm" {
		var purge, pending bool
		err = s.db.QueryRowContext(ctx, `SELECT NOT snapshot_discarded AND spec->>'storage'<>'local' AND spec->>'kind'='session',
			EXISTS(SELECT 1 FROM lksb_task_holders WHERE task_id=$1) FROM lksb_tasks WHERE id=$1`, t.ID).Scan(&purge, &pending)
		if err != nil {
			return "", "", err
		}
		if purge {
			op = opDiscard
		} else if !pending {
			return "", "", nil
		}
	}
	err = s.db.QueryRowContext(ctx, `SELECT n.id FROM lksb_tasks q CROSS JOIN lksb_nodes n
	CROSS JOIN LATERAL (SELECT `+taskDriver+` AS name) d
	CROSS JOIN LATERAL (SELECT n.report->'backends'->d.name AS offer) capability
	WHERE q.id=$1 AND n.id=ANY($2) AND n.seen>now()-$3*interval '1 second' AND `+eligibleWorker+`
	AND (d.name='microvm' OR $4='discard-snapshot' OR EXISTS(
		SELECT 1 FROM lksb_task_holders h WHERE h.task_id=q.id AND h.node_id=n.id))
	ORDER BY (n.id=q.node_id) DESC,n.id LIMIT 1`, t.ID, pq.Array(s.workers), offlineAfter.Seconds(), op).Scan(&node)
	if errors.Is(err, sql.ErrNoRows) {
		return "", op, nil
	}
	return node, op, err
}

func (s store) ackCleanup(ctx context.Context, id, node, op string) error {
	if op == opDiscard {
		_, err := s.db.ExecContext(ctx, "UPDATE lksb_tasks SET snapshot_discarded=true WHERE id=$1 AND state='removing'", id)
		return err
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM lksb_task_holders WHERE task_id=$1 AND node_id=$2", id, node)
	return err
}

// Wake at TTL and idle deadlines even on a quiet cluster.
func (s store) nextDeadline(ctx context.Context) (time.Duration, error) {
	var seconds float64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(EXTRACT(epoch FROM MIN(deadline)-now()),15)::double precision
		FROM (SELECT LEAST(t.expires_at,c.expires_at,
		  CASE WHEN $1>0 AND t.state='running' AND t.tenant<>'@basalt-warm-pool'
		       THEN t.last_used + $1*interval '1 second' END) AS deadline
		  FROM lksb_tasks t LEFT JOIN lksb_sandbox_claims c ON t.id=c.sandbox_id
		  WHERE NOT t.deleting AND t.state<>'deleted') deadlines WHERE deadline>now()`, s.limits.IdleSeconds).Scan(&seconds)
	return time.Duration(min(max(seconds, 0), rescanInterval.Seconds()) * float64(time.Second)), err
}

type dueTask struct {
	id, state, failure          string
	deleting, snapshotDiscarded bool
	holders                     int64
}

func (s store) due(ctx context.Context) ([]dueTask, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id,t.state,t.deleting,t.failure,t.snapshot_discarded,
	CASE WHEN t.state='removing' THEN (SELECT count(*) FROM lksb_task_holders h WHERE h.task_id=t.id) ELSE 0 END
	FROM lksb_tasks t LEFT JOIN lksb_nodes n ON t.node_id=n.id
	WHERE t.state='removing' OR (n.seen>now()-$1*interval '1 second' AND n.id=ANY($3) AND (
	t.state IN ('forking','binding','starting','pausing','resuming','executing','stopping','recovery') OR (t.state='paused' AND t.deleting)
	OR (t.state='failed' AND t.deleting AND t.fork_parent<>'' AND NOT t.provisioned)
	OR (t.state='running' AND (t.spec->>'kind'='job' OR t.deleting OR
	($2>0 AND t.tenant<>'@basalt-warm-pool' AND t.last_used < now()-$2*interval '1 second') OR NOT (n.report->'live' ? t.id)))))
	ORDER BY t.last_used,t.id`, offlineAfter.Seconds(), s.limits.IdleSeconds, pq.Array(s.workers))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dueTask
	for rows.Next() {
		var row dueTask
		if err = rows.Scan(&row.id, &row.state, &row.deleting, &row.failure, &row.snapshotDiscarded, &row.holders); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s store) idle(ctx context.Context, id string) (bool, error) {
	var idle bool
	err := s.db.QueryRowContext(ctx, `SELECT tenant<>'@basalt-warm-pool' AND NOT EXISTS(SELECT 1 FROM lksb_sandbox_claims c WHERE c.sandbox_id=$1) AND $2>0 AND last_used<now()-$2*interval '1 second' FROM lksb_tasks WHERE id=$1`, id, s.limits.IdleSeconds).Scan(&idle)
	return idle, err
}

func (s store) touch(ctx context.Context, id string, exec bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE lksb_tasks SET last_used=now(),first_exec=CASE WHEN $2 THEN COALESCE(first_exec,now()) ELSE first_exec END WHERE id=$1`, id, exec)
	return err
}

func (s store) task(ctx context.Context, id string) (Task, error) {
	return scanTask(s.db.QueryRowContext(ctx, "SELECT "+columns+" FROM lksb_tasks WHERE id=$1", id))
}

type node struct {
	ID   string    `json:"id"`
	Seen time.Time `json:"last_seen"`
	Report
}

func (s store) nodes(ctx context.Context) ([]node, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,seen,report FROM lksb_nodes WHERE id=ANY($1) ORDER BY id", pq.Array(s.workers))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []node{}
	for rows.Next() {
		var n node
		var raw []byte
		if err = rows.Scan(&n.ID, &n.Seen, &raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &n.Report); err != nil {
			return nil, err
		}
		result = append(result, n)
	}
	return result, rows.Err()
}

func (s store) claimStage(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx, "UPDATE lksb_tasks SET stage_attempted=true, first_exec=now(), last_used=now() WHERE id=$1 AND NOT stage_attempted", id)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return unknownOutcome("stage already attempted; execution was not replayed")
	}
	return nil
}

type taskStore interface {
	claimStage(context.Context, string) error
	submit(ctx context.Context, p Principal, key string, spec Spec) (Task, error)
	owned(ctx context.Context, p Principal, id string) (Task, error)
	list(ctx context.Context, p Principal, after string) ([]Task, error)
	heartbeat(ctx context.Context, id string, r Report) error
	online(ctx context.Context, id string) (bool, error)
	place(ctx context.Context) (bool, error)
	action(ctx context.Context, p Principal, id, op string) error
	transition(ctx context.Context, t Task, next, reason string) error
	nextCleanup(context.Context, Task) (string, string, error)
	ackCleanup(context.Context, string, string, string) error
	due(ctx context.Context) ([]dueTask, error)
	idle(ctx context.Context, id string) (bool, error)
	touch(ctx context.Context, id string, exec bool) error
	task(ctx context.Context, id string) (Task, error)
	nodes(ctx context.Context) ([]node, error)
}
