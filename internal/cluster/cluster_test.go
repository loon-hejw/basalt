package cluster

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/metering"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/tracecontext"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func check(t *testing.T, ok bool, args ...any) {
	t.Helper()
	if !ok {
		t.Fatal(args...)
	}
}

func mustVal[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func testStore(t *testing.T) store {
	t.Helper()
	dsn := os.Getenv("BASALT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set BASALT_TEST_DATABASE_URL to use an isolated test schema")
	}
	u := mustVal(url.Parse(dsn))(t)
	admin := mustVal(sql.Open("postgres", dsn))(t)
	t.Cleanup(func() { admin.Close() })
	name := "lksb_test_" + mustVal(taskid.New())(t)
	mustVal(admin.Exec("CREATE SCHEMA " + name))(t)
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + name + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	db := mustVal(sql.Open("postgres", u.String()))(t)
	t.Cleanup(func() { db.Close() })
	mustVal(db.Exec(schema))(t)
	return store{db: db, workers: []string{"a", "b"}, limits: Limits{User: 3, Tenant: 3, Queue: 8}}
}

func requireCode(t *testing.T, err error, code int) {
	t.Helper()
	check(t, err != nil && asAPIError(err).code == code, "want", code, "got", err)
}

func vmReport(live ...string) Report {
	offer := Offer{Arch: "arm64", Template: "devel", Profiles: []string{"nfs"}, Offline: true, OCI: true, Stages: true}
	return Report{Protocol: workerProtocol, Arch: offer.Arch, Runtime: "firecracker", Kernel: "kernel", Template: offer.Template, Drivers: []string{driver.MicroVM}, Backends: map[string]Offer{driver.MicroVM: offer}, CPUs: 2, Memory: 2048, StartSlots: 1, Live: live}
}

func vmReportWith(fn func(*Report, *Offer), live ...string) Report {
	r := vmReport(live...)
	o := r.Backends[driver.MicroVM]
	if fn != nil {
		fn(&r, &o)
	}
	r.Backends[driver.MicroVM] = o
	return r
}

func newFakeWorker(t *testing.T, useTLS bool, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	var s *httptest.Server
	if useTLS {
		s = httptest.NewTLSServer(h)
	} else {
		s = httptest.NewServer(h)
	}
	t.Cleanup(s.Close)
	return s
}

func makeCreds(tokens map[string]Principal) map[string]Principal {
	out := make(map[string]Principal, len(tokens))
	for tok, p := range tokens {
		d := sha256.Sum256([]byte(tok))
		out[hex.EncodeToString(d[:])] = p
	}
	return out
}

func newTestServer(st taskStore, nodeID string, w *httptest.Server, tokens map[string]Principal) *server {
	s := &server{store: st, cfg: ServerConfig{Workers: map[string]string{}, Credentials: makeCreds(tokens)}, clients: map[string]*http.Client{}}
	if w != nil {
		s.cfg.Workers[nodeID], s.clients[nodeID] = w.URL, w.Client()
	}
	return s
}

func doAuthReq(h http.Handler, method, target, token string, body io.Reader, hdrs ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdrs); i += 2 {
		req.Header.Set(hdrs[i], hdrs[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func mustExec(t *testing.T, st store, query string, args ...any) {
	t.Helper()
	mustVal(st.db.Exec(query, args...))(t)
}

func mustSubmit(t *testing.T, st store, p Principal, key string, spec Spec) Task {
	t.Helper()
	must(t, spec.normalize(p))
	return mustVal(st.submit(t.Context(), p, key, spec))(t)
}

func mustMakeRunning(t *testing.T, st store, id, node string) {
	t.Helper()
	mustExec(t, st, "UPDATE lksb_tasks SET node_id=$2,state='running',provisioned=true WHERE id=$1", id, node)
}

func mustPlace(t *testing.T, st store, want bool) {
	t.Helper()
	check(t, mustVal(st.place(t.Context()))(t) == want, "place want", want)
}

func mustTask(t *testing.T, st store, id string) Task {
	t.Helper()
	return mustVal(st.task(t.Context(), id))(t)
}

func mustOwned(t *testing.T, st store, p Principal, id string) Task {
	t.Helper()
	return mustVal(st.owned(t.Context(), p, id))(t)
}

func waitChan[T any](t *testing.T, ch <-chan T, d time.Duration, msg string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(d):
		t.Fatal(msg)
		var zero T
		return zero
	}
}

func TestAdmissionAndPlacement(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	alice, bob := Principal{Tenant: "red", Owner: "alice"}, Principal{Tenant: "blue", Owner: "bob"}
	spec := Spec{Storage: "nfs"}
	must(t, spec.normalize(alice))
	var wg sync.WaitGroup
	ids := make(chan string, 16)
	for range cap(ids) {
		wg.Go(func() {
			if v, err := st.submit(ctx, alice, "one", spec); err != nil {
				t.Error(err)
			} else {
				ids <- v.ID
			}
		})
	}
	wg.Wait()
	close(ids)
	var first string
	for id := range ids {
		check(t, first == "" || id == first, "duplicate sandbox")
		first = id
	}
	check(t, first != "", "missing sandbox")
	other := spec
	other.CPUs++
	_, err := st.submit(ctx, alice, "one", other)
	requireCode(t, err, 409)
	_, err = st.owned(ctx, bob, first)
	requireCode(t, err, 404)
	for _, key := range []string{"two", "three"} {
		mustVal(st.submit(ctx, alice, key, spec))(t)
	}
	_, err = st.submit(ctx, Principal{Tenant: "red", Owner: "other"}, "over", spec)
	requireCode(t, err, 429)
	b := mustVal(st.submit(ctx, bob, "one", spec))(t)
	for _, id := range st.workers {
		must(t, st.heartbeat(ctx, id, vmReport()))
	}
	for range 12 {
		wg.Go(func() {
			if _, err := st.place(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	a, b := mustOwned(t, st, alice, first), mustOwned(t, st, bob, b.ID)
	check(t, a.State == "starting" && b.State == "starting" && a.Node != b.Node, a.Node, a.State, b.Node, b.State)
	mustPlace(t, st, false)
	mustVal(st.due(ctx))(t)
	mustVal(st.idle(ctx, a.ID))(t)
	mustExec(t, st, "UPDATE lksb_nodes SET seen=now()-interval '1 hour' WHERE id=$1", a.Node)
	s := server{store: st, clients: map[string]*http.Client{a.Node: http.DefaultClient}}
	must(t, s.availability(ctx, &a))
	check(t, a.State == "unknown", a.State)
	mustPlace(t, st, false)
}

func TestJobLostReplyAndRecovery(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	p := Principal{Tenant: "team", Owner: "user"}
	task := mustSubmit(t, st, p, "one", Spec{Kind: "job", Storage: "nfs", Args: []string{"do-once"}})
	mustMakeRunning(t, st, task.ID, "a")
	must(t, st.heartbeat(ctx, "a", vmReport()))
	var calls atomic.Int32
	node := newFakeWorker(t, true, func(w http.ResponseWriter, r *http.Request) {
		var c command
		if err := decode(r.Body, &c); err != nil {
			t.Error(err)
			return
		}
		switch c.Op {
		case "call":
			calls.Add(1)
			http.Error(w, "reply lost", 502)
		case "stop":
			jsonReply(w, 200, observation{State: "stopped"})
		case "remove":
			jsonReply(w, 200, observation{State: "absent"})
		}
	})
	s := newTestServer(st, "a", node, nil)
	for range 4 {
		must(t, s.reconcile(ctx, task.ID))
	}
	task = mustOwned(t, st, p, task.ID)
	check(t, calls.Load() == 1 && task.State == "completed" && !task.Provisioned && task.Result != nil && task.Result.OutcomeUnknown, task)
	mustExec(t, st, "UPDATE lksb_tasks SET state='executing',result=NULL WHERE id=$1", task.ID)
	must(t, s.reconcile(ctx, task.ID))
	check(t, calls.Load() == 1, "replayed an in-flight command")
	task = mustOwned(t, st, p, task.ID)
	task.Result = &rpc.Result{Stdout: "a\x00b"}
	must(t, st.transition(ctx, task, "removing", ""))
	task = mustOwned(t, st, p, task.ID)
	check(t, task.Result != nil && task.Result.Stdout == "a\x00b", "bounded output was not preserved")
}

type disconnectedMetricsWriter struct {
	*httptest.ResponseRecorder
	writes int
}

func (w *disconnectedMetricsWriter) Write([]byte) (int, error) { w.writes++; return 0, io.ErrClosedPipe }

func TestMetricsWriteFailureAbortsResponse(t *testing.T) {
	s := newTestServer(nil, "", nil, map[string]Principal{"metrics-test": {Tenant: "t", Owner: "operator", Permissions: []string{permissionNodes}}})
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer metrics-test")
	w := &disconnectedMetricsWriter{ResponseRecorder: httptest.NewRecorder()}
	defer func() { check(t, recover() == http.ErrAbortHandler && w.writes == 1, w.writes) }()
	s.routes().ServeHTTP(w, req)
}

func TestIdentityAndRPCBoundaries(t *testing.T) {
	cfg := ServerConfig{Credentials: makeCreds(map[string]Principal{"a-test-credential": {Tenant: "t", Owner: "u", Permissions: []string{"read"}}})}
	s := server{cfg: cfg}
	for _, tc := range []struct {
		path, method, tok string
		want              int
	}{
		{"/v1/sandboxes", "GET", "", 401}, {"/v1/sandboxes", "POST", "a-test-credential", 403},
		{"/internal/nodes/a", "POST", "a-test-credential", 403}, {"/v1/nodes", "GET", "a-test-credential", 403},
	} {
		check(t, doAuthReq(s.routes(), tc.method, tc.path, tc.tok, nil, "X-Basalt-Tenant", "forged", "X-Basalt-Owner", "forged").Code == tc.want, tc.path)
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer a-test-credential")
	req.Header.Set("X-Basalt-Owner", "forged")
	p, ok := cfg.authenticate(req)
	check(t, ok && p.Owner == "u", "untrusted owner override")
	cfg.IdentityProxies = []string{"gateway.internal"}
	req.Header.Del("Authorization")
	req.Header.Set("X-Basalt-Tenant", "blue")
	req.Header.Set("X-Basalt-Owner", "service-user")
	req.Header.Set("X-Basalt-Permissions", "read execute")
	req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{DNSNames: []string{"gateway.internal"}}}}}
	p, ok = cfg.authenticate(req)
	check(t, ok && p.Tenant == "blue" && p.Owner == "service-user" && p.allows("execute") && !p.allows("manage"), p)
}

func TestIdleStopAndOfflineDiskCleanup(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	p := Principal{Tenant: "red", Owner: "alice"}
	task := mustSubmit(t, st, p, "idle", Spec{Storage: "nfs"})
	st.limits.IdleSeconds = 10
	mustExec(t, st, "UPDATE lksb_tasks SET state='running',node_id='a',provisioned=true,last_used=now()-interval '1 minute' WHERE id=$1", task.ID)
	must(t, st.heartbeat(ctx, "a", vmReport(task.ID)))
	check(t, len(mustVal(st.due(ctx))(t)) == 1, "idle task not due")
	node := newFakeWorker(t, true, func(w http.ResponseWriter, r *http.Request) {
		var c command
		if err := decode(r.Body, &c); err != nil || c.Op != "remove" || c.Task.Node != "b" {
			t.Errorf("unexpected cleanup: %+v %v", c, err)
		}
		jsonReply(w, 200, observation{State: "absent"})
	})
	s := newTestServer(st, "b", node, nil)
	must(t, s.reconcile(ctx, task.ID))
	task = mustOwned(t, st, p, task.ID)
	check(t, task.State == "stopping", task)
	must(t, st.transition(ctx, task, "stopped", ""))
	must(t, st.action(ctx, p, task.ID, "delete"))
	mustExec(t, st, "UPDATE lksb_nodes SET seen=now()-interval '1 hour' WHERE id='a'")
	must(t, st.heartbeat(ctx, "b", vmReport()))
	must(t, s.reconcile(ctx, task.ID))
	task = mustOwned(t, st, p, task.ID)
	check(t, task.State == "deleted" && !task.Provisioned && task.Node == "a", task)
}

func TestStopDrainsToolsWithoutBlockingOtherSandboxes(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	p := Principal{Tenant: "team", Owner: "user", Permissions: []string{"manage", "execute", "read"}}
	one, two := mustSubmit(t, st, p, "first", Spec{Storage: "nfs"}), mustSubmit(t, st, p, "second", Spec{Storage: "nfs"})
	mustExec(t, st, "UPDATE lksb_tasks SET state='running',node_id='a',provisioned=true")
	must(t, st.heartbeat(ctx, "a", Report{Live: []string{one.ID, two.ID}}))
	entered, finish := make(chan struct{}), make(chan struct{})
	var release sync.Once
	node := newFakeWorker(t, true, func(w http.ResponseWriter, r *http.Request) {
		var c command
		if err := decode(r.Body, &c); err != nil {
			t.Error(err)
			return
		}
		if c.Task.ID == one.ID {
			close(entered)
			select {
			case <-finish:
			case <-r.Context().Done():
				return
			}
		}
		jsonReply(w, 200, observation{State: "running", Result: &rpc.Result{Stdout: "ok"}})
	})
	defer release.Do(func() { close(finish) })
	s := newTestServer(st, "a", node, map[string]Principal{"test": p})
	result, stop := make(chan error, 1), make(chan int, 1)
	go func() { _, err := s.call(ctx, p, one.ID, rpc.Request{Op: "exec", Args: []string{"first"}}); result <- err }()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("tool did not start: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("tool did not reach worker")
	}
	go func() { stop <- doAuthReq(s.routes(), "POST", "/v1/sandboxes/"+one.ID+"/stop", "test", nil).Code }()
	check(t, mustVal(s.call(ctx, p, two.ID, rpc.Request{Op: "exec", Args: []string{"second"}}))(t).Stdout == "ok", "second call failed")
	select {
	case code := <-stop:
		t.Fatalf("stop returned %d during active tool", code)
	default:
	}
	release.Do(func() { close(finish) })
	must(t, <-result)
	check(t, <-stop == 202 && mustOwned(t, st, p, one.ID).State == "stopping", "stop did not drain")
}

type queuedReconciles struct {
	taskStore
	ids     []string
	entered chan string
	release chan struct{}
}

func (q *queuedReconciles) place(context.Context) (bool, error) { return false, nil }
func (q *queuedReconciles) due(context.Context) ([]dueTask, error) {
	out := make([]dueTask, len(q.ids))
	for i, id := range q.ids {
		out[i] = dueTask{id: id}
	}
	return out, nil
}
func (q *queuedReconciles) task(ctx context.Context, id string) (Task, error) {
	q.entered <- id
	select {
	case <-q.release:
	case <-ctx.Done():
	}
	return Task{ID: id, State: taskstate.Queued}, nil
}

func TestReconcileBackoffStartsAtCompletion(t *testing.T) {
	q := &queuedReconciles{ids: []string{"pending"}, entered: make(chan string, 1), release: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	s, done := server{store: q}, make(chan error, 1)
	go func() { done <- s.loop(ctx, func(context.Context) error { return nil }) }()
	defer func() { cancel(); must(t, <-done) }()
	waitChan(t, q.entered, 4*time.Second, "scheduler did not start")
	time.Sleep(1550 * time.Millisecond)
	q.release <- struct{}{}
	select {
	case <-q.entered:
		t.Fatal("unchanged state retried immediately after a slow operation")
	case <-time.After(250 * time.Millisecond):
	}
	waitChan(t, q.entered, 3*time.Second, "pending task did not retry")
}

func TestCleanupReceiptsAndDistantDeadline(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	task := mustSubmit(t, st, Principal{Tenant: "red", Owner: "alice"}, "cleanup", Spec{Storage: "nfs"})
	mustExec(t, st, "UPDATE lksb_tasks SET state='removing',expires_at=now()+interval '1000 years' WHERE id=$1", task.ID)
	check(t, mustVal(st.nextDeadline(ctx))(t) == rescanInterval, "distant deadline")
	mustExec(t, st, "INSERT INTO lksb_task_holders(task_id,node_id) VALUES($1,'a')", task.ID)
	progress := func(discarded bool, holders int64) {
		t.Helper()
		due := mustVal(st.due(ctx))(t)
		check(t, len(due) == 1 && due[0].snapshotDiscarded == discarded && due[0].holders == holders, due)
	}
	progress(false, 1)
	must(t, st.ackCleanup(ctx, task.ID, "a", opDiscard))
	progress(true, 1)
	must(t, st.ackCleanup(ctx, task.ID, "a", opRemove))
	progress(true, 0)
}

func TestReconcileBoundsAndRotates(t *testing.T) {
	q := &queuedReconciles{entered: make(chan string, 32), release: make(chan struct{}, maxConcurrentReconciles)}
	for i := range maxConcurrentReconciles + 2 {
		q.ids = append(q.ids, strconv.Itoa(i))
	}
	ctx, cancel := context.WithCancel(t.Context())
	s, done := server{store: q}, make(chan error, 1)
	go func() { done <- s.loop(ctx, func(context.Context) error { return nil }) }()
	defer func() { cancel(); must(t, <-done) }()
	for range maxConcurrentReconciles {
		waitChan(t, q.entered, 4*time.Second, "scheduler did not advance")
	}
	select {
	case id := <-q.entered:
		t.Fatalf("exceeded worker limit with %s", id)
	case <-time.After(15 * time.Millisecond):
	}
	for range maxConcurrentReconciles {
		q.release <- struct{}{}
	}
	seen := map[string]bool{}
	for range maxConcurrentReconciles {
		seen[waitChan(t, q.entered, 4*time.Second, "scheduler did not advance")] = true
	}
	for _, id := range q.ids[maxConcurrentReconciles:] {
		check(t, seen[id], "starved task", id)
	}
}

func TestMCPWritesMaximumFileOverHTTP(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	p := Principal{Tenant: "team", Owner: "builder", Permissions: []string{permissionExecute}}
	task := mustSubmit(t, st, p, "mcp", Spec{Storage: "nfs"})
	mustMakeRunning(t, st, task.ID, "a")
	must(t, st.heartbeat(ctx, "a", vmReport()))
	var written atomic.Int64
	worker := newFakeWorker(t, true, func(w http.ResponseWriter, r *http.Request) {
		var c command
		if err := decode(http.MaxBytesReader(w, r.Body, rpc.MaxMessage), &c); err != nil || c.Tool.Op != rpc.OpWrite || c.Tool.Path != "fixture" {
			t.Error("expected worker file write", err)
			return
		}
		written.Store(int64(len(c.Tool.Data)))
		jsonReply(w, 200, observation{State: taskstate.Running, Result: &rpc.Result{}})
	})
	handler := newTestServer(st, "a", worker, map[string]Principal{"test-token": p}).routes()
	controller := newFakeWorker(t, false, func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer test-token")
		handler.ServeHTTP(w, r)
	})
	session := mustVal(mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: controller.URL + "/v1/sandboxes/" + task.ID + "/mcp", HTTPClient: controller.Client(), DisableStandaloneSSE: true}, nil))(t)
	defer session.Close()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "write_file", Arguments: map[string]string{"path": "fixture", "text": strings.Repeat("x", rpc.MaxFile)}})
	check(t, err == nil && result != nil && !result.IsError && written.Load() == rpc.MaxFile, written.Load(), err)
}

func TestWorkerJobReceiptSurvivesControllerLoss(t *testing.T) {
	dir, task := t.TempDir(), Task{ID: "012345678901234567890123", Tenant: "acme", Owner: "user", Node: "a", State: "executing", Spec: Spec{Kind: "job", Args: []string{"build"}}}
	var n atomic.Int32
	run := func(context.Context, command) observation {
		n.Add(1)
		return observation{State: taskstate.Running, Result: &rpc.Result{Stdout: "done"}}
	}
	for range 2 {
		out := runJobOnce(t.Context(), dir, task, run)
		check(t, out.Result != nil && out.Result.Stdout == "done", out)
	}
	task.Owner = "someone-else"
	out := runJobOnce(t.Context(), dir, task, run)
	check(t, out.Error != "" && n.Load() == 1, out, n.Load())
}

func TestStandbyAcquiresReleasedDatabaseSession(t *testing.T) {
	st := testStore(t)
	s := &server{store: st, wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	primary := mustVal(leader(ctx, st.db))(t)
	_, err := leader(ctx, st.db)
	check(t, errors.Is(err, errStandby), err)
	var e leadership
	done := make(chan struct{})
	go func() { defer close(done); e.run(ctx, st.db, s) }()
	defer func() { cancel(); <-done }()
	probe := func(path string) int {
		return doAuthReq(e.handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })), "GET", path, "", nil).Code
	}
	check(t, probe("/healthz") == 200 && probe("/readyz") == 503, "standby health/readiness mismatch")
	begin := time.Now()
	var pid int
	must(t, primary.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	mustVal(st.db.ExecContext(ctx, "SELECT pg_terminate_backend($1)", pid))(t)
	primary.Close()
	for probe("/readyz") != 200 && time.Since(begin) < 5*time.Second {
		time.Sleep(20 * time.Millisecond)
	}
	check(t, probe("/readyz") == 200, "standby failed to acquire leadership within five seconds")
}

func TestUsageChargesPausedDisksAndScopesOwner(t *testing.T) {
	st, p := testStore(t), Principal{Tenant: "acme", Owner: "user"}
	task := mustSubmit(t, st, p, "usage", Spec{Kind: "session", Storage: "nfs", CPUs: 2, Memory: 256, Disk: 3})
	for _, state := range []string{"starting", "running", "pausing", "paused", "resuming", "running", "stopping", "stopped"} {
		mustExec(t, st, "UPDATE lksb_tasks SET state=$2,provisioned=true WHERE id=$1", task.ID, state)
	}
	var pause, resume time.Time
	must(t, st.db.QueryRow("SELECT min(occurred_at) FILTER(WHERE event_type='paused'),min(occurred_at) FILTER(WHERE event_type='resumed') FROM lksb_usage_events WHERE sandbox_id=$1", task.ID).Scan(&pause, &resume))
	rows := mustVal(metering.Query(t.Context(), st.db, p.Tenant, p.Owner, "", pause, resume, 2))(t)
	check(t, len(rows) == 1 && rows[0].VCPUSeconds == 0 && rows[0].MemoryMiBSeconds == 0 && math.Abs(rows[0].DiskGiBHours-3*resume.Sub(pause).Hours()) <= 1e-8, rows)
	check(t, len(mustVal(metering.Query(t.Context(), st.db, p.Tenant, "other", "", pause, resume, 2))(t)) == 0, "cross-owner usage leaked")
	_, err := st.db.Exec("DELETE FROM lksb_usage_events WHERE sandbox_id=$1", task.ID)
	check(t, err != nil, "usage event could be changed")
}

type publicRoutes map[string]bool

func (routes publicRoutes) HandleFunc(pattern string, _ func(http.ResponseWriter, *http.Request)) {
	if strings.Contains(pattern, "/v1/") {
		routes[strings.ReplaceAll(pattern, "...}", "}")] = true
	}
}

func TestOpenAPIMatchesPublicRoutes(t *testing.T) {
	var spec struct {
		OpenAPI string
		Paths   map[string]map[string]yaml.Node
	}
	must(t, yaml.Unmarshal(mustVal(os.ReadFile("../../docs/openapi.yaml"))(t), &spec))
	check(t, strings.HasPrefix(spec.OpenAPI, "3.1."), spec.OpenAPI)
	routes := publicRoutes{}
	new(server).registerRoutes(routes)
	for path, item := range spec.Paths {
		for method := range item {
			if method == "parameters" {
				continue
			}
			key := strings.ToUpper(method) + " " + path
			check(t, routes[key], "undispatched OpenAPI operation", key)
			delete(routes, key)
		}
	}
	check(t, len(routes) == 0, "public routes missing from OpenAPI:", routes)
}

func TestRemoteTLSIdentity(t *testing.T) {
	srv := newFakeWorker(t, true, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	ca := filepath.Join(t.TempDir(), "ca.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600))
	for _, tc := range []struct{ ca, name string }{{"", ""}, {ca, controllerName}} {
		r := mustVal(OpenRemote(driver.Container, srv.URL, "token", TLSFiles{CA: tc.ca}))(t)
		transport := r.http.Transport.(tracecontext.Transport).Base.(*http.Transport)
		check(t, transport.TLSClientConfig.ServerName == tc.name, tc.ca, transport.TLSClientConfig.ServerName)
		if tc.ca == "" {
			transport.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
			mustVal(r.http.Get(srv.URL))(t).Body.Close()
		}
		r.Close()
	}
}

func TestHibernationEligibilityAndAutoWake(t *testing.T) {
	now := time.Now().UTC()
	base := Task{ID: "sb-rl-1", State: taskstate.Running, Spec: Spec{Kind: "session", Driver: driver.MicroVM, IdleHibernateSeconds: 15}}
	ctr, paused := base, base
	ctr.Spec.Driver, paused.State = driver.Container, taskstate.Paused
	check(t, shouldHibernate(base, now.Add(-20*time.Second), now) && !shouldHibernate(base, now.Add(-5*time.Second), now) && !shouldHibernate(ctr, now.Add(-20*time.Second), now) && shouldAutoWake(paused), "hibernation")
	paused.Spec.IdleHibernateSeconds = 0
	check(t, !shouldAutoWake(paused), "manual pause should not auto-wake")
}

func TestPlanRolloutPlacementSpreads1000ClonesWithCacheAffinity(t *testing.T) {
	nodes := make([]nodeCapacity, 0, 12)
	for i := range 10 {
		nodes = append(nodes, nodeCapacity{ID: "worker-" + string(rune('a'+i)), Arch: "arm64", CPUFingerprint: "neoverse-v2", MemorySnapshot: true, FreeCPUs: 128, FreeMemoryMiB: 256 * 1024})
	}
	nodes = append(nodes,
		nodeCapacity{ID: "worker-x86", Arch: "amd64", CPUFingerprint: "xeon", MemorySnapshot: true, FreeCPUs: 256, FreeMemoryMiB: 512 * 1024},
		nodeCapacity{ID: "worker-nosnap", Arch: "arm64", CPUFingerprint: "neoverse-v2", MemorySnapshot: false, FreeCPUs: 256, FreeMemoryMiB: 512 * 1024},
	)
	plan := mustVal(planRolloutPlacement(nodes, "arm64", "neoverse-v2", 1000, 1, 512, map[string]bool{"worker-a": true, "worker-b": true}))(t)
	total := 0
	for _, n := range plan {
		total += n
	}
	check(t, total == 1000 && plan["worker-x86"] == 0 && plan["worker-nosnap"] == 0 && plan["worker-a"] == 128 && plan["worker-b"] == 128 && len(plan) == 10, total, plan)
}

func TestPlanRolloutPlacementRejectsShortfall(t *testing.T) {
	_, err := planRolloutPlacement([]nodeCapacity{{ID: "w1", Arch: "arm64", MemorySnapshot: true, FreeCPUs: 4, FreeMemoryMiB: 2048}}, "arm64", "", 10, 1, 512, nil)
	requireCode(t, err, 429)
}

func TestInteractiveAdmissionChecksWorkerAndGuest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offer  bool
		result observation
		status int
	}{
		{"previous worker", false, observation{}, 409},
		{"previous guest", true, observation{Error: "unknown tool"}, 409},
		{"current guest", true, observation{Result: &rpc.Result{Stdout: rpc.ProcessCapability}}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			w := newFakeWorker(t, true, func(w http.ResponseWriter, r *http.Request) {
				var cmd command
				if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil || cmd.Tool.Op != rpc.OpProcessCapabilities {
					t.Errorf("capability request %+v, %v", cmd.Tool, err)
				}
				calls.Add(1)
				jsonReply(w, 200, tc.result)
			})
			s := newTestServer(nil, "worker", w, nil)
			s.reportChanged("worker", Report{Backends: map[string]Offer{"microvm": {Processes: tc.offer}}})
			err := s.requireProcessSupport(t.Context(), Task{Node: "worker", Spec: Spec{Driver: "microvm"}}, rpc.OpProcessStart)
			if tc.status == 200 {
				must(t, err)
			} else {
				requireCode(t, err, tc.status)
			}
			check(t, tc.offer == (calls.Load() == 1), calls.Load(), tc.offer)
		})
	}
}

func TestTerminalRejectsCrossOriginHandshake(t *testing.T) {
	r := httptest.NewRequest("GET", "https://controller.example/v1/sandboxes/id/processes/pid/attach", nil)
	r.Header.Set("Origin", "https://workload.example")
	r.Header.Set("Upgrade", "websocket")
	requireCode(t, new(server).attachProcess(httptest.NewRecorder(), r, Principal{}), http.StatusForbidden)
}

func TestBrowserProfileLeaseAndTenantIsolation(t *testing.T) {
	locks := map[string]string{}
	key := func(p Principal, id string) string { return p.Tenant + "\x00" + p.Owner + "\x00" + id }
	acquire := func(p Principal, id, sb, mode string) error {
		if err := driver.ValidateBrowserProfile(&driver.BrowserProfileRef{ID: id, Mode: mode}); err != nil {
			return problem(400, err.Error())
		}
		if mode != "ro" {
			if cur := locks[key(p, id)]; cur != "" && cur != sb {
				return problem(http.StatusConflict, "locked")
			}
			locks[key(p, id)] = sb
		}
		return nil
	}
	del := func(p Principal, id string) error {
		k := key(p, id)
		if cur, ok := locks[k]; !ok {
			return taskProblem(missing, "not found")
		} else if cur != "" {
			return problem(http.StatusConflict, "in use")
		}
		delete(locks, k)
		return nil
	}
	p1, p2 := Principal{Tenant: "t1", Owner: "alice"}, Principal{Tenant: "t2", Owner: "bob"}
	requireCode(t, acquire(p1, "../escape", "sb1", "rw"), 400)
	must(t, acquire(p1, "work-chrome", "sb1", "rw"))
	requireCode(t, acquire(p1, "work-chrome", "sb2", "rw"), http.StatusConflict)
	must(t, acquire(p1, "work-chrome", "sb2", "ro"))
	must(t, acquire(p2, "work-chrome", "sb9", "rw"))
	requireCode(t, del(p1, "work-chrome"), http.StatusConflict)
	locks[key(p1, "work-chrome")] = ""
	must(t, del(p1, "work-chrome"))
}
