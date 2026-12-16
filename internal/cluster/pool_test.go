package cluster

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/policy"
)

func TestWarmPoolClaimAdmission(t *testing.T) {
	st := testStore(t)
	st.limits.User = 1
	ctx := t.Context()
	s := &server{store: st, cfg: ServerConfig{
		Templates: map[string]SandboxTemplate{"build": {Version: "1", TTLSeconds: 600, Spec: Spec{Storage: "nfs", Network: driver.NetEgress, Policy: &policy.Policy{Version: 1, Network: "egress", AllowDomains: []string{"api.github.com"}, Secrets: []string{"GITHUB"}}}}},
		WarmPools: map[string]SandboxWarmPool{"workers": {Template: "build", Replicas: 1}},
	}}
	if err := s.configurePools(ctx, st); err != nil {
		t.Fatal(err)
	}
	pool := s.pools
	if err := pool.maintain(ctx); err != nil {
		t.Fatal(err)
	}
	r := vmReport()
	if err := st.heartbeat(ctx, "a", r); err != nil {
		t.Fatal(err)
	}
	if placed, err := st.place(ctx); err != nil || placed {
		t.Fatal("placed on incompatible worker", err)
	}
	offer := r.Backends[driver.MicroVM]
	offer.WarmClaims = true
	offer.Policy = true
	r.Backends[driver.MicroVM] = offer
	if err := st.heartbeat(ctx, "a", r); err != nil {
		t.Fatal(err)
	}
	if placed, err := st.place(ctx); err != nil || !placed {
		t.Fatal("idle instance not placed", err)
	}
	var id string
	if err := st.db.QueryRow("SELECT sandbox_id FROM lksb_warm_members").Scan(&id); err != nil {
		t.Fatal(err)
	}
	warm, err := st.task(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if warm.Tenant != poolTenant || warm.Spec.Workspace != "" || len(warm.Spec.Policy.Secrets) != 0 {
		t.Fatal(warm)
	}
	warm.Provisioned = true
	if err = st.transition(ctx, warm, taskstate.Running, ""); err != nil {
		t.Fatal(err)
	}
	alice, bob := Principal{Tenant: "red", Owner: "alice"}, Principal{Tenant: "blue", Owner: "bob"}
	claim := SandboxClaim{Template: "build", Workspace: "project"}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			v, hot, e := pool.claim(ctx, alice, "same", claim)
			if e != nil || !hot || v.ID != id || v.Tenant != "red" || v.Owner != "alice" || v.State != bindingState || len(v.Spec.Policy.Secrets) != 1 || v.Spec.Workspace != "project" {
				t.Error(v, hot, e)
			}
		})
	}
	wg.Wait()
	_, _, err = pool.claim(ctx, alice, "over", claim)
	requireCode(t, err, 429)
	_, _, err = pool.claim(ctx, alice, "same", SandboxClaim{Template: "build", Workspace: "other"})
	requireCode(t, err, 409)
	v, hot, err := pool.claim(ctx, bob, "cold", claim)
	if err != nil || hot || v.State != taskstate.Queued || v.ID == id {
		t.Fatal(v, hot, err)
	}
	if _, err = st.db.Exec("UPDATE lksb_sandbox_claims SET expires_at=now()-interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	if err = pool.maintain(ctx); err != nil {
		t.Fatal(err)
	}
	v, err = st.task(ctx, v.ID)
	if err != nil || !v.Deleting || v.State != taskstate.Deleted {
		t.Fatal(v, err)
	}
	v, err = st.task(ctx, id)
	if err != nil || !v.Deleting {
		t.Fatal(v, err)
	}
	var spare int
	if err = st.db.QueryRow("SELECT count(*) FROM lksb_warm_members").Scan(&spare); err != nil || spare != 1 {
		t.Fatal(spare, err)
	}
}

func TestWarmPoolReplacesOfflineMember(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	controller := &server{store: st, cfg: ServerConfig{Templates: map[string]SandboxTemplate{"build": {Version: "v1", Spec: Spec{Storage: "nfs"}}},
		WarmPools: map[string]SandboxWarmPool{"spare": {Template: "build", Replicas: 1}}}}
	if err := controller.configurePools(ctx, st); err != nil {
		t.Fatal(err)
	}
	r := vmReport()
	off := r.Backends[driver.MicroVM]
	off.WarmClaims = true
	r.Backends[driver.MicroVM] = off
	if err := st.heartbeat(ctx, "a", r); err != nil {
		t.Fatal(err)
	}
	if err := controller.pools.maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.place(ctx); err != nil || !ok {
		t.Fatal(ok, err)
	}
	var first string
	if err := st.db.QueryRow("SELECT sandbox_id FROM lksb_warm_members").Scan(&first); err != nil {
		t.Fatal(err)
	}
	original, err := st.task(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	original.Provisioned = true
	if err = st.transition(ctx, original, taskstate.Running, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec("UPDATE lksb_nodes SET seen=now()-interval '1 hour' WHERE id='a'"); err != nil {
		t.Fatal(err)
	}
	if err = st.heartbeat(ctx, "b", r); err != nil {
		t.Fatal(err)
	}
	if err = controller.pools.maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.place(ctx); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err = controller.pools.maintain(ctx); err != nil {
		t.Fatal(err)
	}
	original, err = st.task(ctx, first)
	if err != nil || !original.Deleting {
		t.Fatal(original, err)
	}
	var online int
	if err = st.db.QueryRow("SELECT count(*) FROM lksb_tasks WHERE NOT deleting AND node_id='b' AND state='starting'").Scan(&online); err != nil || online != 1 {
		t.Fatal(online, err)
	}
}

func TestFailedWarmBindRequiresAbsenceBeforeColdStart(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	var call int
	node := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	}))
	defer node.Close()
	s := &server{store: st, clients: map[string]*http.Client{"a": node.Client()}, cfg: ServerConfig{Workers: map[string]string{"a": node.URL},
		Templates: map[string]SandboxTemplate{"build": {Version: "1", TTLSeconds: 600, Spec: Spec{Storage: "nfs"}}}}}
	if err := s.configurePools(ctx, st); err != nil {
		t.Fatal(err)
	}
	claim := SandboxClaim{Template: "build", Workspace: "project"}
	p := Principal{Tenant: "red", Owner: "alice"}
	task, _, err := s.pools.claim(ctx, p, "same-request", claim)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec("UPDATE lksb_tasks SET state='binding',node_id='a',arch='arm64',kernel='old-kernel',template='old-template',placed=now(),disk_ms=51,boot_ms=27,provisioned=true WHERE id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	var expires time.Time
	if err = st.db.QueryRow("UPDATE lksb_sandbox_claims SET warm=true WHERE sandbox_id=$1 RETURNING expires_at", task.ID).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		current, err := st.task(ctx, task.ID)
		if err != nil || current.State != bindingState {
			t.Fatalf("attempt %d placed before cleanup: %s %v", attempt, current.State, err)
		}
		err = s.reconcileClaim(ctx, current)
		if (err != nil) != (attempt == 2) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	got, hot, err := s.pools.claim(ctx, p, "same-request", claim)
	if err != nil || hot || got.ID != task.ID || got.State != taskstate.Queued || got.Node != "" || got.Provisioned || got.Arch != "" || got.Kernel != "" || got.Template != "" || got.DiskMS != 0 || got.BootMS != 0 || got.Placed != nil {
		t.Fatalf("cold fallback: %s hot=%v state=%s: %v", got.ID, hot, got.State, err)
	}
	var after time.Time
	if err = st.db.QueryRow("SELECT expires_at FROM lksb_sandbox_claims WHERE sandbox_id=$1", got.ID).Scan(&after); err != nil || !expires.Equal(after) {
		t.Fatalf("claim expiry changed: %v", err)
	}
}

func TestReleaseDuringWarmImportCancelsWorker(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	entered := make(chan struct{})
	node := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	}))
	defer node.Close()
	s := &server{store: st, clients: map[string]*http.Client{"a": node.Client()}, cfg: ServerConfig{
		Workers:   map[string]string{"a": node.URL},
		Templates: map[string]SandboxTemplate{"build": {Version: "1", TTLSeconds: 600, Spec: Spec{Storage: "nfs"}}},
	}}
	if err := s.configurePools(ctx, st); err != nil {
		t.Fatal(err)
	}
	p := Principal{Tenant: "tenant", Owner: "alice"}
	task, _, err := s.pools.claim(ctx, p, "request", SandboxClaim{Template: "build", Workspace: "project"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec("UPDATE lksb_tasks SET state='binding',node_id='a',provisioned=true WHERE id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	task, err = st.task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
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
	if err := s.releaseClaim(rec, req, p); err != nil || rec.Code != 202 {
		t.Fatalf("release: %v / %d", err, rec.Code)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("binding returned %v", err)
	}
	current, err := st.task(ctx, task.ID)
	if err != nil || !current.Deleting {
		t.Fatalf("deletion not persisted: %v", err)
	}
	if err := s.reconcileClaim(ctx, current); err != nil {
		t.Fatal(err)
	}
	current, err = st.task(ctx, task.ID)
	if err != nil || current.State != taskstate.Deleted {
		t.Fatal(current.State, err)
	}
}
