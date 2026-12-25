package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/workspace"
)

func TestWarmPoolClaimAdmission(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	st.limits.User = 1
	s := &server{store: st, cfg: ServerConfig{
		Templates: map[string]SandboxTemplate{"build": {Version: "1", TTLSeconds: 600, Spec: Spec{Storage: "nfs", Network: driver.NetEgress, Policy: &policy.Policy{Version: 1, Network: "egress", AllowDomains: []string{"api.github.com"}, Secrets: []string{"GITHUB"}}}}},
		WarmPools: map[string]SandboxWarmPool{"workers": {Template: "build", Replicas: 1}},
	}}
	must(t, s.configurePools(ctx, st))
	pool := s.pools
	must(t, pool.maintain(ctx))
	must(t, st.heartbeat(ctx, "a", vmReport()))
	mustPlace(t, st, false)
	must(t, st.heartbeat(ctx, "a", vmReportWith(func(_ *Report, o *Offer) { o.WarmClaims, o.Policy = true, true })))
	mustPlace(t, st, true)
	var id string
	must(t, st.db.QueryRow("SELECT sandbox_id FROM lksb_warm_members").Scan(&id))
	warm := mustTask(t, st, id)
	check(t, warm.Tenant == poolTenant && warm.Spec.Workspace == "" && len(warm.Spec.Policy.Secrets) == 0, warm)
	warm.Provisioned = true
	must(t, st.transition(ctx, warm, taskstate.Running, ""))
	alice, bob := Principal{Tenant: "red", Owner: "alice"}, Principal{Tenant: "blue", Owner: "bob"}
	claim := SandboxClaim{Template: "build", Workspace: "project"}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if v, hot, e := pool.claim(ctx, alice, "same", claim); e != nil || !hot || v.ID != id || v.Tenant != "red" || v.Owner != "alice" || v.State != bindingState || len(v.Spec.Policy.Secrets) != 1 || v.Spec.Workspace != "project" {
				t.Error(v, hot, e)
			}
		})
	}
	wg.Wait()
	_, _, err := pool.claim(ctx, alice, "over", claim)
	requireCode(t, err, 429)
	_, _, err = pool.claim(ctx, alice, "same", SandboxClaim{Template: "build", Workspace: "other"})
	requireCode(t, err, 409)
	v, hot, err := pool.claim(ctx, bob, "cold", claim)
	check(t, err == nil && !hot && v.State == taskstate.Queued && v.ID != id, v, hot, err)
	mustExec(t, st, "UPDATE lksb_sandbox_claims SET expires_at=now()-interval '1 second'")
	must(t, pool.maintain(ctx))
	v = mustTask(t, st, v.ID)
	check(t, v.Deleting && v.State == taskstate.Deleted && mustTask(t, st, id).Deleting, v)
	var spare int
	must(t, st.db.QueryRow("SELECT count(*) FROM lksb_warm_members").Scan(&spare))
	check(t, spare == 1, spare)
}

func TestWarmPoolReplacesOfflineMember(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	controller := &server{store: st, cfg: ServerConfig{Templates: map[string]SandboxTemplate{"build": {Version: "v1", Spec: Spec{Storage: "nfs"}}},
		WarmPools: map[string]SandboxWarmPool{"spare": {Template: "build", Replicas: 1}}}}
	must(t, controller.configurePools(ctx, st))
	r := vmReportWith(func(_ *Report, o *Offer) { o.WarmClaims = true })
	must(t, st.heartbeat(ctx, "a", r))
	must(t, controller.pools.maintain(ctx))
	mustPlace(t, st, true)
	var first string
	must(t, st.db.QueryRow("SELECT sandbox_id FROM lksb_warm_members").Scan(&first))
	original := mustTask(t, st, first)
	original.Provisioned = true
	must(t, st.transition(ctx, original, taskstate.Running, ""))
	mustExec(t, st, "UPDATE lksb_nodes SET seen=now()-interval '1 hour' WHERE id='a'")
	must(t, st.heartbeat(ctx, "b", r))
	must(t, controller.pools.maintain(ctx))
	mustPlace(t, st, true)
	must(t, controller.pools.maintain(ctx))
	check(t, mustTask(t, st, first).Deleting, "offline member not retired")
	var online int
	must(t, st.db.QueryRow("SELECT count(*) FROM lksb_tasks WHERE NOT deleting AND node_id='b' AND state='starting'").Scan(&online))
	check(t, online == 1, online)
}

func TestFailedWarmBindRequiresAbsenceBeforeColdStart(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	var call int
	node := newFakeWorker(t, true, func(w http.ResponseWriter, r *http.Request) {
		var req command
		if err := decode(r.Body, &req); err != nil {
			t.Error(err)
			return
		}
		call++
		if req.Op != bindClaim || req.Task.Deleting != (call > 1) {
			t.Errorf("unexpected bind call %d", call)
		}
		switch call {
		case 1:
			jsonReply(w, 200, observation{Error: "workspace unavailable"})
		case 2:
			jsonReply(w, 200, observation{State: taskstate.Running})
		default:
			jsonReply(w, 200, observation{State: taskstate.Absent})
		}
	})
	s := newTestServer(st, "a", node, nil)
	s.cfg.Templates = map[string]SandboxTemplate{"build": {Version: "1", TTLSeconds: 600, Spec: Spec{Storage: "nfs"}}}
	must(t, s.configurePools(ctx, st))
	claim, p := SandboxClaim{Template: "build", Workspace: "project"}, Principal{Tenant: "red", Owner: "alice"}
	task, _, err := s.pools.claim(ctx, p, "same-request", claim)
	must(t, err)
	mustExec(t, st, "UPDATE lksb_tasks SET state='binding',node_id='a',arch='arm64',kernel='old-kernel',template='old-template',placed=now(),disk_ms=51,boot_ms=27,provisioned=true WHERE id=$1", task.ID)
	var expires time.Time
	must(t, st.db.QueryRow("UPDATE lksb_sandbox_claims SET warm=true WHERE sandbox_id=$1 RETURNING expires_at", task.ID).Scan(&expires))
	for attempt := 1; attempt <= 3; attempt++ {
		current := mustTask(t, st, task.ID)
		check(t, current.State == bindingState, attempt, current.State)
		err = s.reconcileClaim(ctx, current)
		check(t, (err != nil) == (attempt == 2), attempt, err)
	}
	got, hot, err := s.pools.claim(ctx, p, "same-request", claim)
	check(t, err == nil && !hot && got.ID == task.ID && got.State == taskstate.Queued && got.Node == "" && !got.Provisioned && got.Arch == "" && got.Kernel == "" && got.Template == "" && got.DiskMS == 0 && got.BootMS == 0 && got.Placed == nil, got, hot, err)
	var after time.Time
	must(t, st.db.QueryRow("SELECT expires_at FROM lksb_sandbox_claims WHERE sandbox_id=$1", got.ID).Scan(&after))
	check(t, expires.Equal(after), "claim expiry changed")
}

func TestReleaseDuringWarmImportCancelsWorker(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	entered := make(chan struct{})
	node := newFakeWorker(t, true, func(w http.ResponseWriter, r *http.Request) {
		var c command
		if err := decode(r.Body, &c); err != nil {
			t.Error(err)
			return
		}
		if c.Task.Deleting {
			jsonReply(w, 200, observation{State: taskstate.Absent})
			return
		}
		close(entered)
		<-r.Context().Done()
	})
	s := newTestServer(st, "a", node, nil)
	s.cfg.Templates = map[string]SandboxTemplate{"build": {Version: "1", TTLSeconds: 600, Spec: Spec{Storage: "nfs"}}}
	must(t, s.configurePools(ctx, st))
	p := Principal{Tenant: "tenant", Owner: "alice"}
	task, _, err := s.pools.claim(ctx, p, "request", SandboxClaim{Template: "build", Workspace: "project"})
	must(t, err)
	mustExec(t, st, "UPDATE lksb_tasks SET state='binding',node_id='a',provisioned=true WHERE id=$1", task.ID)
	task = mustTask(t, st, task.ID)
	active, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		unlock, ok := s.locks.Enter(active, task.ID, true)
		if !ok {
			done <- active.Err()
			return
		}
		defer unlock()
		done <- s.reconcileClaim(active, task)
	}()
	select {
	case <-entered:
	case <-active.Done():
		t.Fatal("worker did not start binding")
	}
	req := httptest.NewRequestWithContext(active, http.MethodDelete, "/", nil)
	req.SetPathValue("id", task.ID)
	rec := httptest.NewRecorder()
	check(t, s.releaseClaim(rec, req, p) == nil && rec.Code == 202, rec.Code)
	check(t, errors.Is(<-done, context.Canceled), "expected canceled")
	current := mustTask(t, st, task.ID)
	check(t, current.Deleting, "deletion not persisted")
	must(t, s.reconcileClaim(ctx, current))
	check(t, mustTask(t, st, task.ID).State == taskstate.Deleted, "expected deleted")
}

func TestForkReservesAnIdempotentBatchOnItsParentsNode(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	p := Principal{Tenant: "fork", Owner: "alice"}
	must(t, st.heartbeat(ctx, "a", vmReportWith(func(r *Report, o *Offer) { r.CPUs, r.Memory, o.Fork = 8, 4096, true })))
	parent := mustSubmit(t, st, p, "parent", Spec{Storage: "nfs", CPUs: 1, Memory: 256})
	mustPlace(t, st, true)
	parent = mustTask(t, st, parent.ID)
	parent.Provisioned = true
	must(t, st.transition(ctx, parent, "running", ""))
	mustExec(t, st, "UPDATE lksb_tasks SET expires_at=now()+interval '2 hours' WHERE id=$1", parent.ID)
	_, err := st.reserveFork(ctx, p, parent.ID, "too-many", 3)
	requireCode(t, err, 429)
	children := mustVal(st.reserveFork(ctx, p, parent.ID, "fork-two", 2))(t)
	check(t, len(children) == 2 && slices.Equal(mustVal(st.reserveFork(ctx, p, parent.ID, "fork-two", 2))(t), children), children)
	for _, id := range children {
		child := mustOwned(t, st, p, id)
		check(t, child.State == forkState && child.Node == parent.Node && child.ForkParent == parent.ID, child)
		var same bool
		must(t, st.db.QueryRow("SELECT c.expires_at=p.expires_at FROM lksb_tasks c JOIN lksb_tasks p ON p.id=c.fork_parent WHERE c.id=$1", id).Scan(&same))
		check(t, same && slices.Equal(mustVal(st.forkChildren(ctx, id))(t), children), "fork lost deadline or batch")
	}
	_, err = st.reserveFork(ctx, Principal{Tenant: "fork", Owner: "eve"}, parent.ID, "fork-two", 2)
	requireCode(t, err, 404)

	var requests atomic.Int32
	var partial atomic.Bool
	worker := newFakeWorker(t, false, func(w http.ResponseWriter, r *http.Request) {
		var c command
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			t.Error(err)
			return
		}
		if partial.Load() {
			switch {
			case c.Op == "fork":
				jsonReply(w, 200, observation{Error: "batch interrupted"})
			case c.Op == opStatus && c.Task.ID == children[0]:
				if err := st.action(ctx, p, c.Task.ID, "delete"); err != nil {
					t.Error(err)
				}
				jsonReply(w, 200, observation{State: "absent"})
			case c.Op == opRemove && c.Task.ID == children[0]:
				jsonReply(w, 200, observation{State: "absent"})
			default:
				jsonReply(w, 200, observation{State: "running"})
			}
			return
		}
		if c.Op != "fork" || c.Task.ID != parent.ID || !slices.Equal(c.Children, children) {
			t.Errorf("unexpected provision request %v", c)
		}
		requests.Add(1)
		jsonReply(w, 200, observation{State: "running"})
	})
	control := newTestServer(st, "a", worker, nil)
	first := mustTask(t, st, children[0])
	must(t, control.reconcileFork(ctx, first))
	must(t, control.reconcileFork(ctx, first))
	check(t, requests.Load() == 1, "replayed completed fork", requests.Load())
	for _, id := range children {
		state := mustTask(t, st, id)
		check(t, state.State == "running" && state.Provisioned, state)
	}
	partial.Store(true)
	mustExec(t, st, "UPDATE lksb_tasks SET state='forking',deleting=false WHERE id=$1 OR id=$2", children[0], children[1])
	must(t, control.reconcileFork(ctx, Task{ID: children[1], ForkParent: parent.ID}))
	for i, want := range []string{"deleted", "running"} {
		got := mustTask(t, st, children[i])
		check(t, got.State == want && got.Failure == "", i, got.State, got.Failure)
	}
	mustExec(t, st, "UPDATE lksb_tasks SET state='failed',deleting=true,provisioned=false WHERE id=$1", children[0])
	check(t, slices.ContainsFunc(mustVal(st.due(ctx))(t), func(t dueTask) bool { return t.id == children[0] }), "historical deletion not due")
	for _, want := range []string{"removing", "deleted"} {
		must(t, control.reconcile(ctx, children[0]))
		check(t, mustTask(t, st, children[0]).State == want, want)
	}
}

func TestMergeForkFromAnotherWorkerPreservesParentDraft(t *testing.T) {
	child, parent := Task{ID: "0123456789abcdef01234567", Node: "child"}, Task{ID: "0123456789abcdef01234568", Node: "parent"}
	child.ForkParent = parent.ID
	childView, parentView, checkpoint := workspace.Directory(t.TempDir()), workspace.Directory(t.TempDir()), filepath.Join(t.TempDir(), "base.tar.gz")
	write := func(view workspace.Directory, path, data string) {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(string(view), path), []byte(data), 0600))
	}
	write(parentView, "shared", "initial")
	f := mustVal(os.Create(checkpoint))(t)
	_, err := parentView.Export(t.Context(), f)
	f.Close()
	must(t, err)
	write(parentView, "parent-only", "parent")
	write(childView, "shared", "child")
	s := newTestServer(nil, "", nil, nil)
	connect := func(task Task, view workspace.Directory, base string) {
		mux := http.NewServeMux()
		mux.HandleFunc("/internal/fork-files/{driver}/{id}/{part}", func(w http.ResponseWriter, r *http.Request) {
			if task.ID != r.PathValue("id") {
				http.NotFound(w, r)
				return
			}
			serveForkFiles(w, r, view, base)
		})
		node := newFakeWorker(t, true, mux.ServeHTTP)
		s.cfg.Workers[task.Node], s.clients[task.Node] = node.URL, node.Client()
	}
	connect(child, childView, checkpoint)
	connect(parent, parentView, "")
	w := httptest.NewRecorder()
	must(t, s.mergeRemote(t.Context(), w, parent, child))
	check(t, w.Code == 200, w.Code)
	for path, want := range map[string]string{"shared": "child", "parent-only": "parent"} {
		check(t, string(mustVal(os.ReadFile(filepath.Join(string(parentView), path)))(t)) == want, path)
	}
	write(parentView, "shared", "parent's newer draft")
	w = httptest.NewRecorder()
	must(t, s.mergeRemote(t.Context(), w, parent, child))
	check(t, w.Code == 409 && string(mustVal(os.ReadFile(filepath.Join(string(parentView), "shared")))(t)) == "parent's newer draft", w.Code)
}

func TestMergeScratchSharesCapacityAndHandlesOlderWorkers(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		node := newFakeWorker(t, false, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead {
				t.Errorf("unexpected request %s", r.Method)
			}
			if legacy {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("X-Basalt-Fork-Bytes", "16384")
			w.Header().Set("X-Basalt-Fork-Paths", "4")
		})
		view := func() remoteForkView {
			return remoteForkView{url: node.URL + "/", client: node.Client(), budget: map[string]filetree.ArchiveUsage{}}
		}
		n, err := mergeScratch(t.Context(), view(), view())
		check(t, err == nil && n > 0 && (!legacy || n == forkCapacity) && (legacy || 2*n <= forkCapacity), legacy, n, err)
	}
}
