package cluster

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/tracecontext"
	"github.com/lib/pq"
)

const (
	poolTenant   = driver.WarmPoolTenant
	bindingState = "binding"
	bindClaim    = "bind-claim"
)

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
CREATE TABLE IF NOT EXISTS lksb_warm_pools (name text PRIMARY KEY, template_name text NOT NULL, version text NOT NULL, replicas int NOT NULL, spec jsonb NOT NULL);
ALTER TABLE lksb_warm_pools ADD COLUMN IF NOT EXISTS snapshot_memory boolean NOT NULL DEFAULT false;
CREATE TABLE IF NOT EXISTS lksb_warm_members (sandbox_id text PRIMARY KEY REFERENCES lksb_tasks(id),pool_name text NOT NULL,version text NOT NULL);
CREATE INDEX IF NOT EXISTS lksb_warm_members_pool ON lksb_warm_members(pool_name,version);
CREATE TABLE IF NOT EXISTS lksb_sandbox_claims (
 sandbox_id text PRIMARY KEY REFERENCES lksb_tasks(id), tenant text NOT NULL,owner text NOT NULL,request_key text NOT NULL,
 template_name text NOT NULL, workspace_id text NOT NULL, warm boolean NOT NULL, expires_at timestamptz, UNIQUE(tenant,owner,request_key));`

func (s *server) configurePools(ctx context.Context, st store) error {
	m := &poolManager{server: s, store: st, templates: map[string]SandboxTemplate{}, pools: s.cfg.WarmPools}
	if err := withTx(ctx, st.db, func(tx *sql.Tx) error {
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
		names := make([]string, 0, len(m.pools))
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
				ON CONFLICT(name) DO UPDATE SET template_name=excluded.template_name,version=excluded.version,replicas=excluded.replicas,spec=excluded.spec,snapshot_memory=excluded.snapshot_memory`,
				name, p.Template, t.Version, p.Replicas, string(data), t.SnapshotMemory); err != nil {
				return err
			}
			names = append(names, name)
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM lksb_warm_pools WHERE NOT(name=ANY($1))", pq.Array(names))
		return err
	}); err != nil {
		return err
	}
	s.pools = m
	return nil
}

const expiredClaim = `LEAST(t.expires_at,c.expires_at)<=now() OR (c.sandbox_id IS NOT NULL AND $1>0 AND t.state='running' AND t.last_used<now()-$1*interval '1 second')`

func (m *poolManager) maintain(ctx context.Context) error {
	type victim struct {
		claim bool
		id    string
		p     Principal
	}
	retire, err := querySlice(ctx, m.store.db, `
 WITH indexed AS (
   SELECT m.sandbox_id, p.version AS wanted, m.version, p.replicas,
     row_number() OVER(PARTITION BY m.pool_name,m.version ORDER BY
       (t.node_id='' OR (n.id=ANY($2) AND n.seen>now()-$3*interval '1 second')) DESC NULLS LAST, (t.state='running') DESC,t.created,t.id) AS pos
   FROM lksb_warm_members m JOIN lksb_tasks t ON t.id=m.sandbox_id
   LEFT JOIN lksb_warm_pools p ON p.name=m.pool_name LEFT JOIN lksb_nodes n ON n.id=t.node_id
   WHERE NOT t.deleting AND t.state<>'deleted')
 SELECT t.id,t.tenant,t.owner,false FROM indexed i JOIN lksb_tasks t ON t.id=i.sandbox_id
 WHERE i.wanted IS DISTINCT FROM i.version OR i.pos>i.replicas OR t.state IN ('stopped','completed','failed')
 UNION ALL
 SELECT t.id,t.tenant,t.owner,true FROM lksb_tasks t LEFT JOIN lksb_sandbox_claims c ON t.id=c.sandbox_id
 WHERE NOT t.deleting AND t.state<>'deleted' AND (`+expiredClaim+`)`,
		func(rows *sql.Rows) (victim, error) {
			var v victim
			return v, rows.Scan(&v.id, &v.p.Tenant, &v.p.Owner, &v.claim)
		}, m.store.limits.IdleSeconds, pq.Array(m.store.workers), offlineAfter.Seconds())
	if err != nil {
		return err
	}
	for _, v := range retire {
		release, ok := m.server.locks.Enter(ctx, v.id, false)
		if !ok {
			continue
		}
		expired := true
		if v.claim {
			err = m.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM lksb_tasks t LEFT JOIN lksb_sandbox_claims c ON t.id=c.sandbox_id WHERE t.id=$2 AND NOT t.deleting AND (`+expiredClaim+`))`, m.store.limits.IdleSeconds, v.id).Scan(&expired)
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
	const countMembers = `SELECT count(*) FROM lksb_warm_members m JOIN lksb_tasks t ON t.id=m.sandbox_id LEFT JOIN lksb_nodes n ON n.id=t.node_id
 WHERE m.pool_name=$1 AND m.version=$2 AND NOT t.deleting AND (t.state='queued' OR (t.state IN ('starting','running') AND n.id=ANY($3) AND n.seen>now()-$4*interval '1 second'))`
	args := []any{name, t.Version, pq.Array(m.store.workers), offlineAfter.Seconds()}
	var n int
	if err := m.store.db.QueryRowContext(ctx, countMembers, args...).Scan(&n); err != nil || n >= p.Replicas {
		return err
	}
	return withTx(ctx, m.store.db, func(tx *sql.Tx) error {
		if err := lockScope(ctx, tx, "pool/"+name); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, countMembers, args...).Scan(&n); err != nil || n >= p.Replicas {
			return err
		}
		key, err := id.New()
		if err != nil {
			return err
		}
		data, err := json.Marshal(neutralSpec(t.Spec))
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO lksb_tasks(id,tenant,owner,request_key,spec,state) VALUES($1,$2,'pool',$1,$3,'queued')`, key, poolTenant, string(data)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO lksb_warm_members(sandbox_id,pool_name,version) VALUES($1,$2,$3)`, key, name, t.Version)
		return err
	})
}

func neutralSpec(s Spec) Spec {
	s.Workspace = ""
	if len(s.CacheMounts) > 0 && s.CacheProject == "" {
		s.CacheProject = poolTenant
	}
	if s.Policy != nil {
		p := *s.Policy
		p.Secrets = nil
		s.Policy, s.PolicyDigest = &p, p.Digest()
	}
	return s
}

func (m *poolManager) claim(ctx context.Context, p Principal, key string, req SandboxClaim) (Task, bool, error) {
	var result Task
	var hot bool
	err := withTx(ctx, m.store.db, func(tx *sql.Tx) error {
		if err := lockScope(ctx, tx, "tenant/"+p.Tenant); err != nil {
			return err
		}
		var claimed, name, workspace string
		err := tx.QueryRowContext(ctx, "SELECT sandbox_id,template_name,workspace_id,warm FROM lksb_sandbox_claims WHERE tenant=$1 AND owner=$2 AND request_key=$3", p.Tenant, p.Owner, key).Scan(&claimed, &name, &workspace, &hot)
		if err == nil {
			if name != req.Template || workspace != req.Workspace {
				return taskProblem(unavailable, "idempotency key belongs to a different claim")
			}
			result, err = scanTask(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM lksb_tasks WHERE id=$1", claimed))
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		t, ok := m.templates[req.Template]
		if !ok {
			return taskProblem(missing, "unknown sandbox template")
		}
		spec := t.Spec
		if err := p.cachePermission(spec); err != nil {
			return err
		}
		if req.Workspace != "" {
			spec.Workspace = req.Workspace
		}
		if err := m.server.admitPolicy(&spec, p); err != nil {
			return taskProblem(invalid, err.Error())
		}
		data, err := json.Marshal(spec)
		if err != nil {
			return err
		}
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
 AND (n.seen<t.ready OR n.report->'live' ? t.id) ORDER BY t.ready,t.id LIMIT 1 FOR UPDATE OF t`,
			req.Template, t.Version, poolTenant, pq.Array(m.store.workers), offlineAfter.Seconds()).Scan(&claimed)
		hot = err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := m.store.admitFor(ctx, tx, p, !hot); err != nil {
			return err
		}
		tp := tracecontext.Value(ctx)
		if hot {
			if result, err = scanTask(tx.QueryRowContext(ctx, `UPDATE lksb_tasks SET tenant=$2,owner=$3,spec=$4,state='binding',request_key=$1,last_used=now(),ready=NULL,traceparent=$5,expires_at=CASE WHEN $6::int>0 THEN now()+$6*interval '1 second' END WHERE id=$1 RETURNING `+columns,
				claimed, p.Tenant, p.Owner, string(data), tp, t.TTLSeconds)); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM lksb_warm_members WHERE sandbox_id=$1", claimed); err != nil {
				return err
			}
		} else {
			if claimed, err = id.New(); err != nil {
				return err
			}
			if result, err = scanTask(tx.QueryRowContext(ctx, `INSERT INTO lksb_tasks(id,tenant,owner,request_key,spec,state,traceparent,expires_at) VALUES($1,$2,$3,$1,$4,'queued',$5,CASE WHEN $6::int>0 THEN now()+$6*interval '1 second' END) RETURNING `+columns,
				claimed, p.Tenant, p.Owner, string(data), tp, t.TTLSeconds)); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO lksb_sandbox_claims(sandbox_id,tenant,owner,request_key,template_name,workspace_id,warm,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7,CASE WHEN $8::int>0 THEN now()+$8*interval '1 second' END)`,
			claimed, p.Tenant, p.Owner, key, req.Template, req.Workspace, hot, t.TTLSeconds)
		return err
	})
	return result, hot, err
}

func (s *server) submitClaim(w http.ResponseWriter, r *http.Request, p Principal) error {
	key, err := requireIdempotencyKey(r)
	if err != nil {
		return err
	}
	req, err := decodeBody[SandboxClaim](w, r, 64<<10, "invalid sandbox claim")
	if err != nil {
		return err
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
		if t, err = s.store.owned(r.Context(), p, t.ID); err != nil {
			return err
		}
	}
	if t.State == taskstate.Queued || t.Failure != "" {
		hot = false
	}
	w.Header().Set("Location", "/v1/sandboxes/"+t.ID)
	claimType := "cold"
	if hot {
		claimType = "warm"
	}
	w.Header().Set("X-Basalt-Claim", claimType)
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
	if err := s.pools.store.db.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM lksb_sandbox_claims WHERE sandbox_id=$1 AND tenant=$2 AND owner=$3)", r.PathValue("id"), p.Tenant, p.Owner).Scan(&ok); err != nil {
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
		if current, err := s.store.task(ctx, t.ID); err != nil || current.Deleting {
			return err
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
		return withTx(ctx, s.pools.store.db, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "UPDATE lksb_tasks SET state='queued',queued=now(),node_id='',arch='',kernel='',template='',failure='',provisioned=false,placed=NULL,ready=NULL,first_exec=NULL,disk_ms=0,boot_ms=0 WHERE id=$1 AND state='binding' AND NOT deleting", t.ID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, "UPDATE lksb_sandbox_claims SET warm=false WHERE sandbox_id=$1", t.ID)
			return err
		})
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
