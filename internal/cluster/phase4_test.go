package cluster

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/metering"
	"github.com/hejw/basalt/internal/rpc"
)

func TestWorkerJobReceiptSurvivesControllerLoss(t *testing.T) {
	dir := t.TempDir()
	task := Task{ID: "012345678901234567890123", Tenant: "acme", Owner: "user", Node: "a", State: "executing", Spec: Spec{Kind: "job", Args: []string{"build"}}}
	var n atomic.Int32
	run := func(context.Context, command) observation {
		n.Add(1)
		return observation{State: taskstate.Running, Result: &rpc.Result{Stdout: "done"}}
	}
	for range 2 {
		out := runJobOnce(t.Context(), dir, task, run)
		if out.Result == nil || out.Result.Stdout != "done" {
			t.Fatal(out)
		}
	}
	task.Owner = "someone-else"
	if out := runJobOnce(t.Context(), dir, task, run); out.Error == "" || n.Load() != 1 {
		t.Fatal(out, n.Load())
	}
}

func TestStandbyAcquiresReleasedDatabaseSession(t *testing.T) {
	st := testStore(t)
	s := &server{store: st, wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	primary, err := leader(ctx, st.db)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := leader(ctx, st.db); !errors.Is(err, errStandby) {
		t.Fatalf("second leader: %v %v", second, err)
	}
	var e leadership
	done := make(chan struct{})
	go func() { defer close(done); e.run(ctx, st.db, s) }()
	defer func() { cancel(); <-done }()
	check := func(path string) int {
		w := httptest.NewRecorder()
		e.handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })).ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Code
	}
	if check("/healthz") != 200 || check("/readyz") != 503 {
		t.Fatal("standby health/readiness mismatch")
	}
	begin := time.Now()
	var pid int
	if err := primary.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, "SELECT pg_terminate_backend($1)", pid); err != nil {
		t.Fatal(err)
	}
	primary.Close()
	for check("/readyz") != 200 && time.Since(begin) < 5*time.Second {
		time.Sleep(20 * time.Millisecond)
	}
	if check("/readyz") != 200 {
		t.Fatal("standby failed to acquire leadership within five seconds")
	}
	t.Logf("standby acquired leadership in %s", time.Since(begin))
}

func TestUsageChargesPausedDisksAndScopesOwner(t *testing.T) {
	st := testStore(t)
	p := Principal{Tenant: "acme", Owner: "user"}
	spec := Spec{Kind: "session", Storage: "nfs", CPUs: 2, Memory: 256, Disk: 3}
	if err := spec.normalize(p); err != nil {
		t.Fatal(err)
	}
	task, err := st.submit(t.Context(), p, "usage", spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"starting", "running", "pausing", "paused", "resuming", "running", "stopping", "stopped"} {
		if _, err := st.db.Exec("UPDATE lksb_tasks SET state=$2,provisioned=true WHERE id=$1", task.ID, state); err != nil {
			t.Fatal(err)
		}
	}
	var pause, resume time.Time
	if err := st.db.QueryRow("SELECT min(occurred_at) FILTER(WHERE event_type='paused'),min(occurred_at) FILTER(WHERE event_type='resumed') FROM lksb_usage_events WHERE sandbox_id=$1", task.ID).Scan(&pause, &resume); err != nil {
		t.Fatal(err)
	}
	rows, err := metering.Query(t.Context(), st.db, p.Tenant, p.Owner, "", pause, resume, 2)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if u := rows[0]; u.VCPUSeconds != 0 || u.MemoryMiBSeconds != 0 || math.Abs(u.DiskGiBHours-3*resume.Sub(pause).Hours()) > 1e-8 {
		t.Fatal(u)
	}
	if rows, err := metering.Query(t.Context(), st.db, p.Tenant, "other", "", pause, resume, 2); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if _, err := st.db.Exec("DELETE FROM lksb_usage_events WHERE sandbox_id=$1", task.ID); err == nil {
		t.Fatal("usage event could be changed")
	}
}
