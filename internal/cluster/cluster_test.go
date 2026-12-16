package cluster

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testStore(t *testing.T) store {
	t.Helper()
	dsn := os.Getenv("BASALT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set BASALT_TEST_DATABASE_URL to use an isolated test schema")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("invalid test database URL")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	id, err := taskid.New()
	if err != nil {
		t.Fatal(err)
	}
	name := "lksb_test_" + id
	if _, err = admin.Exec("CREATE SCHEMA " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + name + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	return store{db: db, workers: []string{"a", "b"}, limits: Limits{User: 3, Tenant: 3, Queue: 8}}
}

func requireCode(t *testing.T, err error, code int) {
	t.Helper()
	if err == nil || asAPIError(err).code != code {
		t.Fatalf("want %d, got %v", code, err)
	}
}

func TestAdmissionAndPlacement(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	alice := Principal{Tenant: "red", Owner: "alice"}
	bob := Principal{Tenant: "blue", Owner: "bob"}
	spec := Spec{Storage: "nfs"}
	if err := spec.normalize(alice); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	ids := make(chan string, 16)
	for range cap(ids) {
		wg.Go(func() {
			v, err := st.submit(ctx, alice, "one", spec)
			if err != nil {
				t.Error(err)
				return
			}
			ids <- v.ID
		})
	}
	wg.Wait()
	close(ids)
	var first string
	for id := range ids {
		if first != "" && id != first {
			t.Fatal("duplicate sandbox")
		}
		first = id
	}
	if first == "" {
		t.Fatal("missing sandbox")
	}
	other := spec
	other.CPUs++
	_, err := st.submit(ctx, alice, "one", other)
	requireCode(t, err, 409)
	_, err = st.owned(ctx, bob, first)
	requireCode(t, err, 404)
	for _, key := range []string{"two", "three"} {
		if _, err = st.submit(ctx, alice, key, spec); err != nil {
			t.Fatal(err)
		}
	}
	_, err = st.submit(ctx, Principal{Tenant: "red", Owner: "other"}, "over", spec)
	requireCode(t, err, 429)
	b, err := st.submit(ctx, bob, "one", spec)
	if err != nil {
		t.Fatal(err)
	}
	r := vmReport()
	for _, id := range st.workers {
		if err = st.heartbeat(ctx, id, r); err != nil {
			t.Fatal(err)
		}
	}
	for range 12 {
		wg.Go(func() {
			if _, err := st.place(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	a, err := st.owned(ctx, alice, first)
	if err != nil {
		t.Fatal(err)
	}
	b, err = st.owned(ctx, bob, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if a.State != "starting" || b.State != "starting" || a.Node == b.Node {
		t.Fatalf("unfair placements %s:%s %s:%s", a.Node, a.State, b.Node, b.State)
	}
	ok, err := st.place(ctx)
	if err != nil || ok {
		t.Fatalf("overcommit: %v %v", ok, err)
	}
	if _, err = st.due(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = st.idle(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec("UPDATE lksb_nodes SET seen=now()-interval '1 hour' WHERE id=$1", a.Node); err != nil {
		t.Fatal(err)
	}
	s := server{store: st, clients: map[string]*http.Client{a.Node: http.DefaultClient}}
	if err = s.availability(ctx, &a); err != nil || a.State != "unknown" {
		t.Fatalf("disconnected writer %s: %v", a.State, err)
	}
	ok, err = st.place(ctx)
	if err != nil || ok {
		t.Fatal("lost worker freed a reservation")
	}
}

func TestJobLostReplyAndRecovery(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	p := Principal{Tenant: "team", Owner: "user"}
	spec := Spec{Kind: "job", Storage: "nfs", Args: []string{"do-once"}}
	if err := spec.normalize(p); err != nil {
		t.Fatal(err)
	}
	task, err := st.submit(ctx, p, "one", spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec("UPDATE lksb_tasks SET node_id='a',state='running',provisioned=true WHERE id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	if err := st.heartbeat(ctx, "a", vmReport()); err != nil {
		t.Fatal(err)
	}
	node := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	}))
	defer node.Close()
	s := server{store: st, cfg: ServerConfig{Workers: map[string]string{"a": node.URL}}, clients: map[string]*http.Client{"a": node.Client()}}
	for range 4 {
		if err = s.reconcile(ctx, task.ID); err != nil {
			t.Fatal(err)
		}
	}
	task, err = st.owned(ctx, p, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || task.State != "completed" || task.Provisioned || task.Result == nil || !task.Result.OutcomeUnknown {
		t.Fatalf("unexpected result %+v", task)
	}
	// Simulate a control process exiting after dispatch but before saving the reply.
	if _, err = st.db.Exec("UPDATE lksb_tasks SET state='executing',result=NULL WHERE id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.reconcile(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("replayed an in-flight command")
	}
	task, err = st.owned(ctx, p, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	task.Result = &rpc.Result{Stdout: "a\x00b"}
	if err = st.transition(ctx, task, "removing", ""); err != nil {
		t.Fatal(err)
	}
	task, err = st.owned(ctx, p, task.ID)
	if err != nil || task.Result == nil || task.Result.Stdout != "a\x00b" {
		t.Fatal("bounded output was not preserved", err)
	}
}

type disconnectedMetricsWriter struct {
	*httptest.ResponseRecorder
	writes int
}

func (w *disconnectedMetricsWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, io.ErrClosedPipe
}

func TestMetricsWriteFailureAbortsResponse(t *testing.T) {
	key := sha256.Sum256([]byte("metrics-test"))
	s := server{cfg: ServerConfig{Credentials: map[string]Principal{hex.EncodeToString(key[:]): {Tenant: "t", Owner: "operator", Permissions: []string{permissionNodes}}}}}
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer metrics-test")
	w := &disconnectedMetricsWriter{ResponseRecorder: httptest.NewRecorder()}
	defer func() {
		if p := recover(); p != http.ErrAbortHandler || w.writes != 1 {
			t.Fatalf("metrics disconnect: panic %v, %d writes", p, w.writes)
		}
	}()
	s.routes().ServeHTTP(w, req)
}

func TestIdentityAndRPCBoundaries(t *testing.T) {
	d := sha256.Sum256([]byte("a-test-credential"))
	cfg := ServerConfig{Credentials: map[string]Principal{hex.EncodeToString(d[:]): {Tenant: "t", Owner: "u", Permissions: []string{"read"}}}}
	s := server{cfg: cfg}
	for _, tc := range []struct {
		path, method string
		bearer       bool
		want         int
	}{
		{"/v1/sandboxes", "GET", false, 401}, {"/v1/sandboxes", "POST", true, 403},
		{"/internal/nodes/a", "POST", true, 403}, {"/v1/nodes", "GET", true, 403},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("X-Basalt-Tenant", "forged")
		req.Header.Set("X-Basalt-Owner", "forged")
		if tc.bearer {
			req.Header.Set("Authorization", "Bearer a-test-credential")
		}
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("%s got %d", tc.path, w.Code)
		}
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer a-test-credential")
	req.Header.Set("X-Basalt-Owner", "forged")
	p, ok := cfg.authenticate(req)
	if !ok || p.Owner != "u" {
		t.Fatal("untrusted owner override")
	}
	cfg.IdentityProxies = []string{"gateway.internal"}
	req.Header.Del("Authorization")
	req.Header.Set("X-Basalt-Tenant", "blue")
	req.Header.Set("X-Basalt-Owner", "service-user")
	req.Header.Set("X-Basalt-Permissions", "read execute")
	req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{DNSNames: []string{"gateway.internal"}}}}}
	p, ok = cfg.authenticate(req)
	if !ok || p.Tenant != "blue" || p.Owner != "service-user" || !p.allows("execute") || p.allows("manage") {
		t.Fatalf("gateway principal: %+v", p)
	}
}

func TestIdleStopAndOfflineDiskCleanup(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	p := Principal{Tenant: "red", Owner: "alice"}
	spec := Spec{Storage: "nfs"}
	if err := spec.normalize(p); err != nil {
		t.Fatal(err)
	}
	task, err := st.submit(ctx, p, "idle", spec)
	if err != nil {
		t.Fatal(err)
	}
	st.limits.IdleSeconds = 10
	if _, err = st.db.Exec("UPDATE lksb_tasks SET state='running',node_id='a',provisioned=true,last_used=now()-interval '1 minute' WHERE id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	if err = st.heartbeat(ctx, "a", vmReport(task.ID)); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.due(ctx); err != nil || len(ids) != 1 {
		t.Fatalf("idle task not due: %v %v", ids, err)
	}
	s := server{store: st}
	if err = s.reconcile(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	task, err = st.owned(ctx, p, task.ID)
	if err != nil || task.State != "stopping" {
		t.Fatalf("idle stop: %+v %v", task, err)
	}
	if err = st.transition(ctx, task, "stopped", ""); err != nil {
		t.Fatal(err)
	}
	if err = st.action(ctx, p, task.ID, "delete"); err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec("UPDATE lksb_nodes SET seen=now()-interval '1 hour' WHERE id='a'"); err != nil {
		t.Fatal(err)
	}
	if err = st.heartbeat(ctx, "b", vmReport()); err != nil {
		t.Fatal(err)
	}
	node := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var c command
		if err := decode(r.Body, &c); err != nil || c.Op != "remove" || c.Task.Node != "b" {
			t.Errorf("unexpected cleanup: %+v %v", c, err)
		}
		jsonReply(w, 200, observation{State: "absent"})
	}))
	defer node.Close()
	s.cfg.Workers = map[string]string{"b": node.URL}
	s.clients = map[string]*http.Client{"b": node.Client()}
	if err = s.reconcile(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	task, err = st.owned(ctx, p, task.ID)
	if err != nil || task.State != "deleted" || task.Provisioned || task.Node != "a" {
		t.Fatalf("cleanup: %+v %v", task, err)
	}
}

func TestStopDrainsToolsWithoutBlockingOtherSandboxes(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	p := Principal{Tenant: "team", Owner: "user", Permissions: []string{"manage", "execute", "read"}}
	spec := Spec{Storage: "nfs"}
	if err := spec.normalize(p); err != nil {
		t.Fatal(err)
	}
	one, err := st.submit(ctx, p, "first", spec)
	if err != nil {
		t.Fatal(err)
	}
	two, err := st.submit(ctx, p, "second", spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec("UPDATE lksb_tasks SET state='running',node_id='a',provisioned=true"); err != nil {
		t.Fatal(err)
	}
	if err = st.heartbeat(ctx, "a", Report{Live: []string{one.ID, two.ID}}); err != nil {
		t.Fatal(err)
	}
	entered, finish := make(chan struct{}), make(chan struct{})
	var release sync.Once
	node := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	}))
	defer node.Close()
	defer release.Do(func() { close(finish) })
	hash := sha256.Sum256([]byte("test"))
	s := server{store: st, cfg: ServerConfig{Workers: map[string]string{"a": node.URL}, Credentials: map[string]Principal{hex.EncodeToString(hash[:]): p}},
		clients: map[string]*http.Client{"a": node.Client()}}
	result := make(chan error, 1)
	go func() {
		_, err := s.call(ctx, p, one.ID, rpc.Request{Op: "exec", Args: []string{"first"}})
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("tool did not start: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("tool did not reach worker")
	}
	stop := make(chan int, 1)
	go func() {
		req := httptest.NewRequest("POST", "/v1/sandboxes/"+one.ID+"/stop", nil)
		req.Header.Set("Authorization", "Bearer test")
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, req)
		stop <- w.Code
	}()
	other, err := s.call(ctx, p, two.ID, rpc.Request{Op: "exec", Args: []string{"second"}})
	if err != nil || other.Stdout != "ok" {
		t.Fatal(other, err)
	}
	select {
	case code := <-stop:
		t.Fatalf("stop returned %d during active tool", code)
	default:
	}
	release.Do(func() { close(finish) })
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if code := <-stop; code != 202 {
		t.Fatalf("stop returned %d", code)
	}
	task, err := st.owned(ctx, p, one.ID)
	if err != nil || task.State != "stopping" {
		t.Fatalf("stop did not drain: %+v %v", task, err)
	}
}

type queuedReconciles struct {
	taskStore
	ids     []string
	entered chan string
	release chan struct{}
}

func (q *queuedReconciles) place(context.Context) (bool, error) { return false, nil }

func (q *queuedReconciles) due(context.Context) ([]dueTask, error) {
	var out []dueTask
	for _, id := range q.ids {
		out = append(out, dueTask{id: id})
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
	s := server{store: q}
	done := make(chan error, 1)
	go func() { done <- s.loop(ctx, func(context.Context) error { return nil }) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-q.entered:
	case <-time.After(4 * time.Second):
		t.Fatal("scheduler did not start")
	}
	time.Sleep(1550 * time.Millisecond)
	q.release <- struct{}{}
	select {
	case <-q.entered:
		t.Fatal("unchanged state retried immediately after a slow operation")
	case <-time.After(250 * time.Millisecond):
	}
	select {
	case <-q.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("pending task did not retry")
	}
}

func TestCleanupReceiptsAndDistantDeadline(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	p := Principal{Tenant: "red", Owner: "alice"}
	spec := Spec{Storage: "nfs"}
	if err := spec.normalize(p); err != nil {
		t.Fatal(err)
	}
	task, err := st.submit(ctx, p, "cleanup", spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec("UPDATE lksb_tasks SET state='removing',expires_at=now()+interval '1000 years' WHERE id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	delay, err := st.nextDeadline(ctx)
	if err != nil || delay != rescanInterval {
		t.Fatalf("distant deadline: %v, %v", delay, err)
	}
	if _, err = st.db.Exec("INSERT INTO lksb_task_holders(task_id,node_id) VALUES($1,'a')", task.ID); err != nil {
		t.Fatal(err)
	}
	progress := func(discarded bool, holders int64) {
		t.Helper()
		due, err := st.due(ctx)
		if err != nil || len(due) != 1 || due[0].snapshotDiscarded != discarded || due[0].holders != holders {
			t.Fatalf("cleanup progress: %+v, %v", due, err)
		}
	}
	progress(false, 1)
	if err = st.ackCleanup(ctx, task.ID, "a", opDiscard); err != nil {
		t.Fatal(err)
	}
	progress(true, 1)
	if err = st.ackCleanup(ctx, task.ID, "a", opRemove); err != nil {
		t.Fatal(err)
	}
	progress(true, 0)
}

func TestReconcileBoundsAndRotates(t *testing.T) {
	q := &queuedReconciles{entered: make(chan string, 32), release: make(chan struct{}, maxConcurrentReconciles)}
	for i := range maxConcurrentReconciles + 2 {
		q.ids = append(q.ids, strconv.Itoa(i))
	}
	ctx, cancel := context.WithCancel(t.Context())
	s := server{store: q}
	done := make(chan error, 1)
	go func() { done <- s.loop(ctx, func(context.Context) error { return nil }) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	read := func() string {
		t.Helper()
		select {
		case id := <-q.entered:
			return id
		case <-time.After(4 * time.Second):
			t.Fatal("scheduler did not advance")
			return ""
		}
	}
	for range maxConcurrentReconciles {
		read()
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
		seen[read()] = true
	}
	for _, id := range q.ids[maxConcurrentReconciles:] {
		if !seen[id] {
			t.Errorf("starved task %s", id)
		}
	}
}

func TestMCPWritesMaximumFileOverHTTP(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	p := Principal{Tenant: "team", Owner: "builder", Permissions: []string{permissionExecute}}
	spec := Spec{Storage: "nfs"}
	if err := spec.normalize(p); err != nil {
		t.Fatal(err)
	}
	task, err := st.submit(ctx, p, "mcp", spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec("UPDATE lksb_tasks SET node_id='a',state='running',provisioned=true WHERE id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	if err = st.heartbeat(ctx, "a", vmReport()); err != nil {
		t.Fatal(err)
	}
	var written atomic.Int64
	worker := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var c command
		if err := decode(http.MaxBytesReader(w, r.Body, rpc.MaxMessage), &c); err != nil {
			t.Error(err)
			return
		}
		if c.Tool.Op != rpc.OpWrite || c.Tool.Path != "fixture" {
			t.Error("expected worker file write")
			return
		}
		written.Store(int64(len(c.Tool.Data)))
		jsonReply(w, 200, observation{State: taskstate.Running, Result: &rpc.Result{}})
	}))
	defer worker.Close()
	token := sha256.Sum256([]byte("test-token"))
	s := server{store: st, clients: map[string]*http.Client{"a": worker.Client()}, cfg: ServerConfig{
		Credentials: map[string]Principal{hex.EncodeToString(token[:]): p}, Workers: map[string]string{"a": worker.URL}}}
	handler := s.routes()
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer test-token")
		handler.ServeHTTP(w, r)
	}))
	defer controller.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: controller.URL + "/v1/sandboxes/" + task.ID + "/mcp", HTTPClient: controller.Client(), DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "write_file", Arguments: map[string]string{"path": "fixture", "text": strings.Repeat("x", rpc.MaxFile)}})
	if err != nil || result == nil || result.IsError || written.Load() != rpc.MaxFile {
		t.Fatalf("write_file delivered %d bytes: %v", written.Load(), err)
	}
}
