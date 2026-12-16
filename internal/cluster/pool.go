package cluster

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hejw/basalt/internal/tracecontext"
	"net/http"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/lib/pq"
)

const poolTenant = driver.WarmPoolTenant
const bindingState = "binding"
const bindClaim = "bind-claim"

type SandboxTemplate struct {
	Version        string `json:"version"`
	Spec           Spec   `json:"spec"`
	TTLSeconds     int    `json:"ttl_seconds,omitempty"`
	SnapshotMemory bool   `json:"snapshot_memory,omitempty"`
}
type SandboxWarmPool struct {
	Template string `json:"template"`
	Replicas int    `json:"replicas"`
}
type SandboxClaim struct {
	Template  string `json:"template"`
	Workspace string `json:"workspace_id,omitempty"`
}
type poolManager struct {
	server    *server
	store     store
	templates map[string]SandboxTemplate
	pools     map[string]SandboxWarmPool
}

const poolSchema = `
CREATE TABLE IF NOT EXISTS lksb_warm_pools (
 name text PRIMARY KEY, template_name text NOT NULL, version text NOT NULL, replicas int NOT NULL, spec jsonb NOT NULL
);
ALTER TABLE lksb_warm_pools ADD COLUMN IF NOT EXISTS snapshot_memory boolean NOT NULL DEFAULT false;
CREATE TABLE IF NOT EXISTS lksb_warm_members (
 sandbox_id text PRIMARY KEY REFERENCES lksb_tasks(id),pool_name text NOT NULL,version text NOT NULL
);
CREATE INDEX IF NOT EXISTS lksb_warm_members_pool ON lksb_warm_members(pool_name,version);
CREATE TABLE IF NOT EXISTS lksb_sandbox_claims (
 sandbox_id text PRIMARY KEY REFERENCES lksb_tasks(id), tenant text NOT NULL,owner text NOT NULL,request_key text NOT NULL,
 template_name text NOT NULL, workspace_id text NOT NULL, warm boolean NOT NULL, expires_at timestamptz,
 UNIQUE(tenant,owner,request_key)
);`

func (s *server) configurePools(ctx context.Context, st store) error {
	m := &poolManager{server: s, store: st, templates: map[string]SandboxTemplate{}, pools: s.cfg.WarmPools}
	tx, err := transaction(ctx, st.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for name, t := range s.cfg.Templates {
		if !validWorker(name) || t.Version == "" || t.TTLSeconds < 0 {
			return fmt.Errorf("invalid sandbox template %q", name)
		}
		if t.Spec.Kind != "" && t.Spec.Kind != "session" {
			return fmt.Errorf("template %s must create a session", name)
		}
		if t.SnapshotMemory && t.Spec.backend() != driver.MicroVM {
			return fmt.Errorf("template %s: snapshot_memory requires microvm driver", name)
		}
		if err := s.admitPolicy(&t.Spec, Principal{Tenant: poolTenant, Owner: "pool"}); err != nil {
			return fmt.Errorf("template %s: %w", name, err)
		}
		b, err := json.Marshal(t)
		if err != nil {
			return err
		}
		t.Version = fmt.Sprintf("%s/%x", t.Version, sha256.Sum256(b))
		m.templates[name] = t
	}
	names := []string{}
	for name, p := range m.pools {
		t, ok := m.templates[p.Template]
		if !validWorker(name) || !ok || p.Replicas < 0 {
			return fmt.Errorf("invalid sandbox warm pool %q", name)
		}
		data, err := json.Marshal(t.Spec)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO lksb_warm_pools(name,template_name,version,replicas,spec,snapshot_memory) VALUES($1,$2,$3,$4,$5,$6)
  ON CONFLICT(name) DO UPDATE SET template_name=excluded.template_name,version=excluded.version,replicas=excluded.replicas,spec=excluded.spec,snapshot_memory=excluded.snapshot_memory`, name, p.Template, t.Version, p.Replicas, string(data), t.SnapshotMemory); err != nil {
			return err
		}
		names = append(names, name)
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM lksb_warm_pools WHERE NOT(name=ANY($1))", pq.Array(names)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.pools = m
	return nil
}

const expiredClaim = `LEAST(t.expires_at,c.expires_at)<=now() OR (c.sandbox_id IS NOT NULL AND $1>0 AND t.state='running' AND t.last_used<now()-$1*interval '1 second')`

func (m *poolManager) maintain(ctx context.Context) error {
	// Retire expired claims plus members of removed, resized or replaced templates.
	rows, err := m.store.db.QueryContext(ctx, `
 WITH indexed AS (
   SELECT m.sandbox_id, p.version AS wanted, m.version, p.replicas,
     row_number() OVER(PARTITION BY m.pool_name,m.version ORDER BY
       (t.node_id='' OR (n.id=ANY($2) AND n.seen>now()-$3*interval '1 second')) DESC NULLS LAST,
       (t.state='running') DESC,t.created,t.id) AS pos
   FROM lksb_warm_members m JOIN lksb_tasks t ON t.id=m.sandbox_id
   LEFT JOIN lksb_warm_pools p ON p.name=m.pool_name LEFT JOIN lksb_nodes n ON n.id=t.node_id
   WHERE NOT t.deleting AND t.state<>'deleted'
 )
 SELECT t.id,t.tenant,t.owner,false FROM indexed i JOIN lksb_tasks t ON t.id=i.sandbox_id
 WHERE i.wanted IS DISTINCT FROM i.version OR i.pos>i.replicas OR t.state IN ('stopped','completed','failed')
 UNION ALL
 SELECT t.id,t.tenant,t.owner,true FROM lksb_tasks t LEFT JOIN lksb_sandbox_claims c ON t.id=c.sandbox_id
 WHERE NOT t.deleting AND t.state<>'deleted' AND
 (`+expiredClaim+`)`,
		m.store.limits.IdleSeconds, pq.Array(m.store.workers), offlineAfter.Seconds())
	if err != nil {
		return err
	}
	type victim struct {
		claim bool
		id    string
		p     Principal
	}
	var retire []victim
	for rows.Next() {
		var v victim
		if err = rows.Scan(&v.id, &v.p.Tenant, &v.p.Owner, &v.claim); err != nil {
			rows.Close()
			return err
		}
		retire = append(retire, v)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, v := range retire {
		release, ok := m.server.locks.Enter(ctx, v.id, false)
		if !ok {
			continue
		}
		expired := true
		if v.claim {
			// An exec may have finished between the candidate query and acquiring its gate.
			err = m.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM lksb_tasks t LEFT JOIN lksb_sandbox_claims c ON t.id=c.sandbox_id
			WHERE t.id=$2 AND NOT t.deleting AND (`+expiredClaim+`))`, m.store.limits.IdleSeconds, v.id).Scan(&expired)
		}
		if err == nil && expired {
			err = m.store.action(ctx, v.p, v.id, "delete")
		}
		release()
		if err != nil {
			var te *taskError
			if !errors.As(err, &te) || te.kind != missing {
				return err
			}
		}
	}
	for name, p := range m.pools {
		if err = m.refill(ctx, name, p); err != nil {
			return err
		}
	}
	_, err = m.store.db.ExecContext(ctx, "DELETE FROM lksb_warm_members m USING lksb_tasks t WHERE t.id=m.sandbox_id AND t.state='deleted'")
	return err
}

func (m *poolManager) refill(ctx context.Context, name string, p SandboxWarmPool) error {
	t := m.templates[p.Template]
	const countMembers = `SELECT count(*) FROM lksb_warm_members m JOIN lksb_tasks t ON t.id=m.sandbox_id
 LEFT JOIN lksb_nodes n ON n.id=t.node_id
 WHERE m.pool_name=$1 AND m.version=$2 AND NOT t.deleting AND (t.state='queued' OR (
 t.state IN ('starting','running') AND n.id=ANY($3) AND n.seen>now()-$4*interval '1 second'))`
	args := []any{name, t.Version, pq.Array(m.store.workers), offlineAfter.Seconds()}
	var n int
	if err := m.store.db.QueryRowContext(ctx, countMembers, args...).Scan(&n); err != nil {
		return err
	}
	if n >= p.Replicas {
		return nil
	}
	tx, err := transaction(ctx, m.store.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockScope(ctx, tx, "pool/"+name); err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, countMembers, args...).Scan(&n)
	if err != nil {
		return err
	}
	// Start at most one replacement per pool per reconcile, allowing queued user work to proceed.
	if n >= p.Replicas {
		return nil
	}
	key, err := id.New()
	if err != nil {
		return err
	}
	warm := neutralSpec(t.Spec)
	data, err := json.Marshal(warm)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO lksb_tasks(id,tenant,owner,request_key,spec,state) VALUES($1,$2,'pool',$1,$3,'queued')`, key, poolTenant, string(data)); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO lksb_warm_members(sandbox_id,pool_name,version) VALUES($1,$2,$3)`, key, name, t.Version); err != nil {
		return err
	}
	return tx.Commit()
}

func neutralSpec(s Spec) Spec {
	s.Workspace = ""
	if len(s.CacheMounts) > 0 && s.CacheProject == "" {
		s.CacheProject = poolTenant
	}
	if s.Policy != nil {
		p := *s.Policy
		p.Secrets = nil
		s.Policy = &p
		s.PolicyDigest = p.Digest()
	}
	return s
}

func (m *poolManager) claim(ctx context.Context, p Principal, key string, req SandboxClaim) (Task, bool, error) {
	tx, err := transaction(ctx, m.store.db)
	if err != nil {
		return Task{}, false, err
	}
	defer tx.Rollback()
	if err = lockScope(ctx, tx, "tenant/"+p.Tenant); err != nil {
		return Task{}, false, err
	}
	var claimed, name, workspace string
	var hot bool
	err = tx.QueryRowContext(ctx, "SELECT sandbox_id,template_name,workspace_id,warm FROM lksb_sandbox_claims WHERE tenant=$1 AND owner=$2 AND request_key=$3", p.Tenant, p.Owner, key).Scan(&claimed, &name, &workspace, &hot)
	if err == nil {
		if name != req.Template || workspace != req.Workspace {
			return Task{}, false, taskProblem(unavailable, "idempotency key belongs to a different claim")
		}
		t, e := scanTask(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM lksb_tasks WHERE id=$1", claimed))
		return t, hot, e
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Task{}, false, err
	}
	t, ok := m.templates[req.Template]
	if !ok {
		return Task{}, false, taskProblem(missing, "unknown sandbox template")
	}
	spec := t.Spec
	if err := p.cachePermission(spec); err != nil {
		return Task{}, false, err
	}
	if req.Workspace != "" {
		spec.Workspace = req.Workspace
	}
	if err = m.server.admitPolicy(&spec, p); err != nil {
		return Task{}, false, taskProblem(invalid, err.Error())
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return Task{}, false, err
	}
	// Pick a ready instance in this HTTP transaction. Capacity reservations already belong to that worker.
	err = tx.QueryRowContext(ctx, `SELECT t.id FROM lksb_warm_members m JOIN lksb_warm_pools p ON p.name=m.pool_name AND p.version=m.version
 JOIN lksb_tasks t ON t.id=m.sandbox_id JOIN lksb_nodes n ON n.id=t.node_id
 WHERE p.template_name=$1 AND p.version=$2 AND t.state='running' AND NOT t.deleting AND t.tenant=$3
 AND n.id=ANY($4) AND n.seen>now()-$5*interval '1 second'
 AND COALESCE((n.report->'backends'->(t.spec->>'driver')->>'warm_claims')::boolean,false)
 AND (NOT COALESCE((t.spec->>'hard_disk_quota')::boolean,false) OR COALESCE((n.report->'backends'->(t.spec->>'driver')->>'hard_disk_quota')::boolean,false))
 AND (NOT COALESCE((t.spec->>'writable_root')::boolean,false) OR COALESCE((n.report->'backends'->(t.spec->>'driver')->>'writable_root')::boolean,false))
 AND (NOT COALESCE((t.spec->>'allow_package_install')::boolean,false) OR COALESCE((n.report->'backends'->(t.spec->>'driver')->>'package_install')::boolean,false))
 AND n.report->>'arch'=t.arch AND n.report->'backends'->(t.spec->>'driver')->>'template'=t.template
 AND (t.spec->>'driver'<>'microvm' OR n.report->>'kernel_sha256'=t.kernel)
 AND (n.seen<t.ready OR n.report->'live' ? t.id)
 ORDER BY t.ready,t.id LIMIT 1 FOR UPDATE OF t`, req.Template, t.Version, poolTenant, pq.Array(m.store.workers), offlineAfter.Seconds()).Scan(&claimed)
	hot = err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Task{}, false, err
	}
	if err = m.store.admitFor(ctx, tx, p, !hot); err != nil {
		return Task{}, false, err
	}
	if hot {
		if _, err = tx.ExecContext(ctx, `UPDATE lksb_tasks SET tenant=$2,owner=$3,spec=$4,state='binding',request_key=$1,last_used=now(),ready=NULL WHERE id=$1`, claimed, p.Tenant, p.Owner, string(data)); err != nil {
			return Task{}, false, err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM lksb_warm_members WHERE sandbox_id=$1", claimed); err != nil {
			return Task{}, false, err
		}
	} else {
		if claimed, err = id.New(); err != nil {
			return Task{}, false, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO lksb_tasks(id,tenant,owner,request_key,spec,state) VALUES($1,$2,$3,$1,$4,'queued')`, claimed, p.Tenant, p.Owner, string(data)); err != nil {
			return Task{}, false, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE lksb_tasks SET traceparent=$2 WHERE id=$1`, claimed, tracecontext.Value(ctx)); err != nil {
		return Task{}, false, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO lksb_sandbox_claims(sandbox_id,tenant,owner,request_key,template_name,workspace_id,warm,expires_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,CASE WHEN $8::int>0 THEN now()+$8*interval '1 second' END)`, claimed, p.Tenant, p.Owner, key, req.Template, req.Workspace, hot, t.TTLSeconds); err != nil {
		return Task{}, false, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE lksb_tasks SET expires_at=(SELECT expires_at FROM lksb_sandbox_claims WHERE sandbox_id=$1) WHERE id=$1", claimed); err != nil {
		return Task{}, false, err
	}
	result, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM lksb_tasks WHERE id=$1", claimed))
	if err != nil {
		return Task{}, false, err
	}
	return result, hot, tx.Commit()
}

func (s *server) submitClaim(w http.ResponseWriter, r *http.Request, p Principal) error {
	key := r.Header.Get("Idempotency-Key")
	if len(key) == 0 || len(key) > 128 {
		return problem(400, "provide an Idempotency-Key of 1..128 bytes")
	}
	var req SandboxClaim
	if err := decode(http.MaxBytesReader(w, r.Body, 64<<10), &req); err != nil {
		return problem(400, "invalid sandbox claim")
	}
	if s.pools == nil {
		return problem(404, "sandbox templates unavailable")
	}
	t, hot, err := s.pools.claim(r.Context(), p, key, req)
	if err != nil {
		return err
	}
	if t.State == bindingState {
		done, ok := s.locks.Enter(r.Context(), t.ID, true)
		if !ok {
			return r.Context().Err()
		}
		err = s.reconcile(r.Context(), t.ID)
		done()
		if err != nil {
			return err
		}
		t, err = s.store.owned(r.Context(), p, t.ID)
		if err != nil {
			return err
		}
	}
	if t.State == taskstate.Queued || t.Failure != "" {
		hot = false
	}
	w.Header().Set("Location", "/v1/sandboxes/"+t.ID)
	if hot {
		w.Header().Set("X-Basalt-Claim", "warm")
	} else {
		w.Header().Set("X-Basalt-Claim", "cold")
	}
	code := http.StatusAccepted
	if t.State == taskstate.Running {
		code = http.StatusOK
	}
	return s.show(w, r.Context(), code, t)
}

func (s *server) releaseClaim(w http.ResponseWriter, r *http.Request, p Principal) error {
	if s.pools == nil {
		return problem(404, "claim not found")
	}
	var ok bool
	err := s.pools.store.db.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM lksb_sandbox_claims WHERE sandbox_id=$1 AND tenant=$2 AND owner=$3)", r.PathValue("id"), p.Tenant, p.Owner).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return taskProblem(missing, "claim not found")
	}
	return s.lifecycle("delete")(w, r, p)
}

func (s *server) reconcileClaim(ctx context.Context, t Task) error {
	assignment := t
	if t.Failure != "" {
		assignment.Deleting = true
	}
	bindCtx := ctx
	if !assignment.Deleting {
		var cancel context.CancelFunc
		bindCtx, cancel = context.WithCancel(ctx)
		s.bindCancels.Store(t.ID, cancel)
		defer func() { s.bindCancels.Delete(t.ID); cancel() }()
		current, err := s.store.task(ctx, t.ID)
		if err != nil {
			return err
		}
		if current.Deleting {
			return nil
		}
	}
	o, err := s.rpc(bindCtx, assignment, bindClaim, rpc.Request{})
	if err != nil {
		return err
	}
	if assignment.Deleting {
		if o.Error != "" || o.State != taskstate.Absent {
			return fmt.Errorf("retire warm member: %s %s", o.State, o.Error)
		}
		t.Provisioned = false
		if t.Spec.backend() != driver.MicroVM {
			if err = s.store.ackCleanup(ctx, t.ID, t.Node, opRemove); err != nil {
				return err
			}
		}
		if t.Deleting {
			return s.store.transition(ctx, t, taskstate.Deleted, "")
		}
		tx, err := transaction(ctx, s.pools.store.db)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err = tx.ExecContext(ctx, "UPDATE lksb_tasks SET state='queued',queued=now(),node_id='',arch='',kernel='',template='',failure='',provisioned=false,placed=NULL,ready=NULL,first_exec=NULL,disk_ms=0,boot_ms=0 WHERE id=$1 AND state='binding' AND NOT deleting", t.ID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE lksb_sandbox_claims SET warm=false WHERE sandbox_id=$1", t.ID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if o.Error != "" {
		_, err = s.pools.store.db.ExecContext(ctx, "UPDATE lksb_tasks SET failure=$2 WHERE id=$1 AND state='binding'", t.ID, o.Error)
		return err
	}
	if o.State == taskstate.Running {
		return s.store.transition(ctx, t, taskstate.Running, "")
	}
	return nil
}
