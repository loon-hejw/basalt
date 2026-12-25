package cluster

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/tracecontext"
	"github.com/lib/pq"
	"golang.org/x/sync/errgroup"
)

const rolloutSchema = `
ALTER TABLE lksb_checkpoints ADD COLUMN IF NOT EXISTS artifact_uri text NOT NULL DEFAULT '';
ALTER TABLE lksb_checkpoints ADD COLUMN IF NOT EXISTS arch text NOT NULL DEFAULT '';
ALTER TABLE lksb_checkpoints ADD COLUMN IF NOT EXISTS cpu_fingerprint text NOT NULL DEFAULT '';
ALTER TABLE lksb_checkpoints ADD COLUMN IF NOT EXISTS published boolean NOT NULL DEFAULT false;

CREATE TABLE IF NOT EXISTS lksb_rollout_batches (
 id text PRIMARY KEY,
 tenant text NOT NULL,
 owner text NOT NULL,
 request_key text NOT NULL,
 checkpoint_id text NOT NULL REFERENCES lksb_checkpoints(id),
 requested_count int NOT NULL,
 ready_count int NOT NULL DEFAULT 0,
 failed_count int NOT NULL DEFAULT 0,
 state text NOT NULL,
 children text[] NOT NULL DEFAULT '{}',
 ttl_seconds int NOT NULL DEFAULT 300,
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(tenant, owner, request_key)
);
CREATE INDEX IF NOT EXISTS lksb_rollout_owner ON lksb_rollout_batches(tenant, owner, created_at DESC);
`

const maxRolloutCount = 10000

type RolloutBatch struct {
	ID             string    `json:"id"`
	Tenant         string    `json:"tenant,omitempty"`
	Owner          string    `json:"owner,omitempty"`
	CheckpointID   string    `json:"checkpoint_id"`
	RequestedCount int       `json:"requested_count"`
	ReadyCount     int       `json:"ready_count"`
	FailedCount    int       `json:"failed_count"`
	State          string    `json:"state"`
	Children       []string  `json:"children"`
	TTLSeconds     int       `json:"ttl_seconds"`
	CreatedAt      time.Time `json:"created_at"`
}

type nodeCapacity struct {
	ID, Arch, CPUFingerprint string
	MemorySnapshot           bool
	FreeCPUs                 float64
	FreeMemoryMiB            int
}

func planRolloutPlacement(nodes []nodeCapacity, arch, cpuFP string, count int, perCPU float64, perMem int, preferred map[string]bool) (map[string]int, error) {
	if count <= 0 || count > maxRolloutCount {
		return nil, problem(400, "rollout count must be between 1 and 10000")
	}
	perCPU, perMem = cmp.Or(perCPU, 1), cmp.Or(perMem, 256)
	type slot struct {
		id         string
		cap, alloc int
		pref       bool
	}
	var eligible []slot
	totalCap := 0
	for _, n := range nodes {
		if !n.MemorySnapshot || (arch != "" && n.Arch != "" && n.Arch != arch) || (cpuFP != "" && n.CPUFingerprint != "" && n.CPUFingerprint != cpuFP) {
			continue
		}
		if c := min(int(n.FreeCPUs/perCPU), n.FreeMemoryMiB/perMem); c > 0 {
			eligible = append(eligible, slot{id: n.ID, cap: c, pref: preferred[n.ID]})
			totalCap += c
		}
	}
	if totalCap < count {
		return nil, problem(429, "insufficient cluster capacity across eligible workers for rollout")
	}
	slices.SortFunc(eligible, func(a, b slot) int {
		if a.pref != b.pref {
			if a.pref {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.cap, a.cap); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	split := 0
	for split < len(eligible) && eligible[split].pref {
		split++
	}
	remaining := count
	for _, group := range [][]slot{eligible[:split], eligible[split:]} {
		for progressed := true; remaining > 0 && len(group) > 0 && progressed; {
			progressed = false
			for i := range group {
				if remaining > 0 && group[i].alloc < group[i].cap {
					group[i].alloc++
					remaining--
					progressed = true
				}
			}
		}
	}
	plan := make(map[string]int, len(eligible))
	for _, s := range eligible {
		if s.alloc > 0 {
			plan[s.id] = s.alloc
		}
	}
	return plan, nil
}

type batchCloneRequest struct {
	CheckpointID string   `json:"checkpoint_id"`
	ArtifactURI  string   `json:"artifact_uri"`
	Peers        []string `json:"peers,omitempty"`
	Tasks        []Task   `json:"tasks"`
}
type batchCloneResponse struct{ Observations []observation `json:"observations"` }
type batchRemoveRequest struct{ Tasks []Task `json:"tasks"` }

func (s *server) loadRolloutChildren(ctx context.Context, st store, p Principal, batchID string) ([]string, error) {
	var children []string
	err := st.db.QueryRowContext(ctx, `SELECT children FROM lksb_rollout_batches WHERE id=$1 AND tenant=$2 AND owner=$3`,
		batchID, p.Tenant, p.Owner).Scan(pq.Array(&children))
	return children, notFoundErr(err, "rollout batch not found")
}

func (s *server) publishCheckpoint(w http.ResponseWriter, r *http.Request, p Principal) error {
	cpID := r.PathValue("id")
	st, err := s.pgStore()
	if err != nil {
		return err
	}
	var sandboxID, gen string
	if err := st.db.QueryRowContext(r.Context(), `SELECT sandbox_id, generation FROM lksb_checkpoints WHERE id=$1 AND tenant=$2 AND owner=$3`,
		cpID, p.Tenant, p.Owner).Scan(&sandboxID, &gen); err != nil {
		return notFoundErr(err, "checkpoint not found")
	}
	t, err := s.store.owned(r.Context(), p, sandboxID)
	if err != nil {
		return err
	}
	artifactURI := "chunks://" + p.Tenant + "/" + cpID
	if _, err := st.db.ExecContext(r.Context(), `UPDATE lksb_checkpoints SET published=true, artifact_uri=$4, arch=$5 WHERE id=$1 AND tenant=$2 AND owner=$3`,
		cpID, p.Tenant, p.Owner, artifactURI, t.Arch); err != nil {
		return err
	}
	jsonReply(w, http.StatusOK, map[string]any{"checkpoint_id": cpID, "published": true, "artifact_uri": artifactURI, "arch": t.Arch})
	return nil
}

func (s *server) cloneCheckpoint(w http.ResponseWriter, r *http.Request, p Principal) error {
	cpID := r.PathValue("id")
	key, err := requireIdempotencyKey(r)
	if err != nil {
		return err
	}
	req, err := decodeBody[struct {
		Count      int `json:"count"`
		TTLSeconds int `json:"ttl_seconds,omitempty"`
	}](w, r, 4096, "invalid clone request")
	if err != nil {
		return err
	}
	if req.Count <= 0 || req.Count > maxRolloutCount {
		return problem(400, "count must be between 1 and 10000")
	}
	req.TTLSeconds = cmp.Or(req.TTLSeconds, 300)
	st, err := s.pgStore()
	if err != nil {
		return err
	}
	var sandboxID, artifactURI, arch, cpuFP string
	var published bool
	if err := st.db.QueryRowContext(r.Context(), `SELECT sandbox_id, artifact_uri, arch, cpu_fingerprint, published
		FROM lksb_checkpoints WHERE id=$1 AND tenant=$2 AND owner=$3`, cpID, p.Tenant, p.Owner).Scan(&sandboxID, &artifactURI, &arch, &cpuFP, &published); err != nil {
		return notFoundErr(err, "checkpoint not found")
	}
	if !published {
		return problem(409, "checkpoint must be published before cross-node clone")
	}
	parent, err := s.store.owned(r.Context(), p, sandboxID)
	if err != nil {
		return err
	}
	caps, err := querySlice(r.Context(), st.db, `SELECT n.id, COALESCE(n.report->>'arch',''),
		COALESCE((n.report->'backends'->'microvm'->>'memory_snapshot')::boolean, false),
		(n.report->>'allocatable_cpus')::numeric - used.cpu,
		(n.report->>'allocatable_memory_mib')::int - used.mem
		FROM lksb_nodes n CROSS JOIN `+nodeUsageSQL+`
		WHERE n.seen > now() - $1 * interval '1 second'`,
		func(rows *sql.Rows) (nodeCapacity, error) {
			var nc nodeCapacity
			return nc, rows.Scan(&nc.ID, &nc.Arch, &nc.MemorySnapshot, &nc.FreeCPUs, &nc.FreeMemoryMiB)
		}, offlineAfter.Seconds())
	if err != nil {
		return err
	}
	preferred := map[string]bool{}
	if parent.Node != "" {
		preferred[parent.Node] = true
	}
	plan, err := planRolloutPlacement(caps, arch, cpuFP, req.Count, parent.Spec.CPUs, parent.Spec.Memory, preferred)
	if err != nil {
		return err
	}
	batchID, err := taskid.New()
	if err != nil {
		return err
	}
	specJSON, err := json.Marshal(parent.Spec)
	if err != nil {
		return err
	}
	ids, nodes, reqKeys := make([]string, 0, req.Count), make([]string, 0, req.Count), make([]string, 0, req.Count)
	byNode := make(map[string][]Task, len(plan))
	deadline := time.Now().UTC().Add(time.Duration(req.TTLSeconds) * time.Second)
	for nodeID, n := range plan {
		for range n {
			cid, err := taskid.New()
			if err != nil {
				return err
			}
			ids, nodes, reqKeys = append(ids, cid), append(nodes, nodeID), append(reqKeys, "rollout-"+batchID+"-"+cid)
			byNode[nodeID] = append(byNode[nodeID], Task{
				ID: cid, Tenant: p.Tenant, Owner: p.Owner, Spec: parent.Spec, State: forkState,
				Node: nodeID, Arch: arch, Kernel: parent.Kernel, Template: parent.Template, ForkParent: parent.ID,
			})
		}
	}
	if err := withTx(r.Context(), st.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(r.Context(), `INSERT INTO lksb_tasks(id,tenant,owner,request_key,spec,state,node_id,arch,kernel,template,placed,fork_parent,expires_at,traceparent)
			SELECT u.id, $1, $2, u.rkey, $3::jsonb, $4, u.node_id, $5, $6, $7, now(), $8, $9, $10
			FROM unnest($11::text[], $12::text[], $13::text[]) AS u(id, rkey, node_id)`,
			p.Tenant, p.Owner, string(specJSON), forkState, arch, parent.Kernel, parent.Template, parent.ID, deadline, tracecontext.Value(r.Context()),
			pq.Array(ids), pq.Array(reqKeys), pq.Array(nodes)); err != nil {
			return err
		}
		_, err := tx.ExecContext(r.Context(), `INSERT INTO lksb_rollout_batches(id,tenant,owner,request_key,checkpoint_id,requested_count,state,children,ttl_seconds)
			VALUES($1,$2,$3,$4,$5,$6,'cloning',$7,$8)`, batchID, p.Tenant, p.Owner, key, cpID, req.Count, pq.Array(ids), req.TTLSeconds)
		return err
	}); err != nil {
		return err
	}
	var peers []string
	if parent.Node != "" && s.cfg.Workers[parent.Node] != "" {
		peers = append(peers, s.cfg.Workers[parent.Node])
	}
	var g errgroup.Group
	var mu sync.Mutex
	var readyCount, failedCount int
	for nodeID, tasks := range byNode {
		g.Go(func() error {
			c := s.clients[nodeID]
			var resp batchCloneResponse
			var err error
			if c != nil {
				err = post(r.Context(), c, s.cfg.Workers[nodeID]+"/internal/batch-clone", batchCloneRequest{
					CheckpointID: cpID, ArtifactURI: artifactURI, Peers: peers, Tasks: tasks,
				}, &resp)
			}
			mu.Lock()
			defer mu.Unlock()
			if c == nil || err != nil {
				failedCount += len(tasks)
				return nil
			}
			for _, obs := range resp.Observations {
				if obs.Error == "" {
					readyCount++
				} else {
					failedCount++
				}
			}
			return nil
		})
	}
	_ = g.Wait()
	state := "ready"
	if failedCount > 0 && readyCount > 0 {
		state = "partial"
	} else if failedCount > 0 {
		state = "failed"
	}
	_, _ = st.db.ExecContext(r.Context(), `UPDATE lksb_rollout_batches SET ready_count=$2, failed_count=$3, state=$4 WHERE id=$1`, batchID, readyCount, failedCount, state)
	jsonReply(w, http.StatusCreated, RolloutBatch{
		ID: batchID, Tenant: p.Tenant, Owner: p.Owner, CheckpointID: cpID, RequestedCount: req.Count,
		ReadyCount: readyCount, FailedCount: failedCount, State: state, Children: ids, TTLSeconds: req.TTLSeconds, CreatedAt: time.Now().UTC(),
	})
	return nil
}

func (s *server) getRollout(w http.ResponseWriter, r *http.Request, p Principal) error {
	st, err := s.pgStore()
	if err != nil {
		return err
	}
	var b RolloutBatch
	if err := st.db.QueryRowContext(r.Context(), `SELECT id,tenant,owner,checkpoint_id,requested_count,ready_count,failed_count,state,children,ttl_seconds,created_at
		FROM lksb_rollout_batches WHERE id=$1 AND tenant=$2 AND owner=$3`, r.PathValue("id"), p.Tenant, p.Owner).Scan(
		&b.ID, &b.Tenant, &b.Owner, &b.CheckpointID, &b.RequestedCount, &b.ReadyCount, &b.FailedCount, &b.State, pq.Array(&b.Children), &b.TTLSeconds, &b.CreatedAt); err != nil {
		return notFoundErr(err, "rollout batch not found")
	}
	jsonReply(w, http.StatusOK, b)
	return nil
}

func (s *server) execRollout(w http.ResponseWriter, r *http.Request, p Principal) error {
	batchID := r.PathValue("id")
	req, err := decodeBody[struct {
		Commands map[string][]string `json:"commands,omitempty"`
		Args     []string            `json:"args,omitempty"`
		Timeout  int                 `json:"timeout_seconds,omitempty"`
	}](w, r, 4<<20, "invalid rollout exec request")
	if err != nil {
		return err
	}
	st, err := s.pgStore()
	if err != nil {
		return err
	}
	children, err := s.loadRolloutChildren(r.Context(), st, p, batchID)
	if err != nil {
		return err
	}
	results := make(map[string]rpc.Result, len(children))
	var mu sync.Mutex
	sem := make(chan struct{}, 64)
	var g errgroup.Group
	for _, cid := range children {
		args := req.Args
		if len(req.Commands) > 0 {
			var ok bool
			if args, ok = req.Commands[cid]; !ok {
				continue
			}
		}
		if len(args) == 0 {
			continue
		}
		g.Go(func() error {
			sem <- struct{}{}
			defer func() { <-sem }()
			res, err := s.call(r.Context(), p, cid, rpc.Request{Op: rpc.OpExec, Args: args, Timeout: req.Timeout})
			if err != nil {
				res = rpc.Result{Error: err.Error(), ExitCode: -1}
			}
			mu.Lock()
			results[cid] = res
			mu.Unlock()
			return nil
		})
	}
	_ = g.Wait()
	jsonReply(w, http.StatusOK, map[string]any{"batch_id": batchID, "results": results})
	return nil
}

func (s *server) deleteRollout(w http.ResponseWriter, r *http.Request, p Principal) error {
	batchID := r.PathValue("id")
	st, err := s.pgStore()
	if err != nil {
		return err
	}
	children, err := s.loadRolloutChildren(r.Context(), st, p, batchID)
	if err != nil {
		return err
	}
	byNode := map[string][]Task{}
	for _, cid := range children {
		if t, err := s.store.owned(r.Context(), p, cid); err == nil && t.Node != "" {
			byNode[t.Node] = append(byNode[t.Node], t)
		}
	}
	var g errgroup.Group
	for nodeID, tasks := range byNode {
		g.Go(func() error {
			if c := s.clients[nodeID]; c != nil {
				_ = post(r.Context(), c, s.cfg.Workers[nodeID]+"/internal/batch-remove", batchRemoveRequest{Tasks: tasks}, nil)
			}
			return nil
		})
	}
	_ = g.Wait()
	_, _ = st.db.ExecContext(r.Context(), `UPDATE lksb_rollout_batches SET state='destroyed' WHERE id=$1`, batchID)
	w.WriteHeader(http.StatusNoContent)
	return nil
}
