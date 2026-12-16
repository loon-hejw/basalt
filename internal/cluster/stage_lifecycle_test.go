package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
)

func TestStageFinishesWithFreshIdleDeadline(t *testing.T) {
	st := testStore(t)
	st.limits.IdleSeconds = 10
	ctx := t.Context()
	owner := Principal{Tenant: "t", Owner: "u"}
	spec := Spec{Kind: "stage", Storage: "nfs", Args: []string{"build"}}
	if err := spec.normalize(owner); err != nil {
		t.Fatal(err)
	}
	task, err := st.submit(ctx, owner, "long-stage", spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec("UPDATE lksb_tasks SET state='running',node_id='a' WHERE id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	if err = st.heartbeat(ctx, "a", vmReport(task.ID)); err != nil {
		t.Fatal(err)
	}
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			cmd, err := rpc.ReadStageCommand(w, r)
			if err != nil || cmd.Stdin == nil {
				t.Error("expected forwarded stage stdin", err)
				return
			}
			if b, err := io.ReadAll(cmd.Stdin); err != nil || string(b) != "stage input" {
				t.Error("forwarded stdin", string(b), err)
			}
			// Advance the stored activity time while the stage holds its task gate.
			if _, err := st.db.Exec("UPDATE lksb_tasks SET last_used=now()-interval '1 minute' WHERE id=$1", task.ID); err != nil {
				t.Error(err)
			}
		}
		io.WriteString(w, "stage")
	}))
	defer worker.Close()
	s := server{store: st, cfg: ServerConfig{Workers: map[string]string{"a": worker.URL}}, clients: map[string]*http.Client{"a": worker.Client()}}
	request := func(method string, body io.Reader) *http.Request {
		r := httptest.NewRequest(method, "/stage", body)
		r.SetPathValue("id", task.ID)
		return r
	}
	cmd, _ := json.Marshal(rpc.StageCommand{Args: spec.Args})
	body, mime, err := (rpc.StageCommand{Args: spec.Args, Stdin: strings.NewReader("stage input")}).RequestBody()
	if err != nil {
		t.Fatal(err)
	}
	post := request("POST", body)
	post.Header.Set("Content-Type", mime)
	if err = s.stage(httptest.NewRecorder(), post, owner); err != nil {
		t.Fatal(err)
	}
	idle, err := st.idle(ctx, task.ID)
	if err != nil || idle {
		t.Fatal("stage expired at completion", idle, err)
	}
	if err = s.stage(httptest.NewRecorder(), request("GET", nil), owner); err != nil {
		t.Fatal(err)
	}
	if replay := s.stage(httptest.NewRecorder(), request("POST", bytes.NewReader(cmd)), owner); replay == nil || !asAPIError(replay).unknown {
		t.Fatal("expected single-use stage claim", replay)
	}
	upload := request("PUT", nil)
	upload.ContentLength = (int64(spec.Disk) << 30) + 1
	requireCode(t, s.stage(httptest.NewRecorder(), upload, owner), 413)
}

func TestRecoverSessionIntermediateStates(t *testing.T) {
	st := testStore(t)
	p := Principal{Tenant: "team", Owner: "user"}
	ctx := t.Context()
	spec := Spec{Driver: driver.Container}
	if err := spec.normalize(p); err != nil {
		t.Fatal(err)
	}
	task, err := st.submit(ctx, p, "recover", spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ phase, from, worker, failure, want string }{
		{"starting", "", "created", "start failed", "removing"},
		{"recovery", "starting", "created", "", "starting"},
		{"recovery", "stopping", "sync-pending", "upload pending", "stopping"},
		{"stopping", "", "stopped", "", "stopped"},
	} {
		t.Run(row.phase+"-"+row.worker, func(t *testing.T) {
			if _, err := st.db.Exec("UPDATE lksb_tasks SET state=$1,recovery_from=$2,node_id='a' WHERE id=$3", row.phase, row.from, task.ID); err != nil {
				t.Fatal(err)
			}
			worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				jsonReply(w, 200, observation{State: row.worker, Error: row.failure})
			}))
			defer worker.Close()
			s := server{store: st, cfg: ServerConfig{Workers: map[string]string{"a": worker.URL}}, clients: map[string]*http.Client{"a": worker.Client()}}
			if err := s.reconcile(ctx, task.ID); err != nil {
				t.Fatal(err)
			}
			got, err := st.task(ctx, task.ID)
			if err != nil || got.State != row.want {
				t.Fatal(got, err)
			}
		})
	}
}

func TestRemoteFractionalCPUAndNetworkAdmission(t *testing.T) {
	var admitted Spec
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&admitted); err != nil {
			t.Error(err)
		}
		http.Error(w, "fixture capacity limit", 429)
	}))
	defer api.Close()
	r := Remote{driver: driver.Container, http: api.Client(), url: api.URL, headers: make(http.Header)}
	s := driver.Spec{CPUs: .5, Args: []string{"true"}}
	_, err := r.RunJob(t.Context(), s, driver.JobIO{})
	if err == nil || !strings.Contains(err.Error(), "429") || admitted.CPUs != .5 || admitted.Network != driver.NetNone {
		t.Fatal(admitted, err)
	}
	r.driver = driver.MicroVM
	if _, err := r.RunJob(context.Background(), s, driver.JobIO{}); err == nil || !strings.Contains(err.Error(), "integral") {
		t.Fatal(err)
	}
}

func TestMigrationAndDeletionRequireMatchingRuntimeAndHolders(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	p := Principal{Tenant: "t", Owner: "u"}
	report := func(version string) Report {
		o := Offer{Arch: "arm64", Template: version, Profiles: []string{"shared"}, Offline: true}
		return Report{Protocol: workerProtocol, Arch: o.Arch, Drivers: []string{driver.Native}, Backends: map[string]Offer{driver.Native: o}, CPUs: 4, Memory: 4096, StartSlots: 1}
	}
	beat := func(node, version string) {
		t.Helper()
		if err := st.heartbeat(ctx, node, report(version)); err != nil {
			t.Fatal(err)
		}
	}
	offline := func(node string) {
		t.Helper()
		if _, err := st.db.Exec("UPDATE lksb_nodes SET seen=now()-interval '1 hour' WHERE id=$1", node); err != nil {
			t.Fatal(err)
		}
	}
	spec := Spec{Driver: driver.Native, Storage: "shared"}
	if err := spec.normalize(p); err != nil {
		t.Fatal(err)
	}
	task, err := st.submit(ctx, p, "move", spec)
	if err != nil {
		t.Fatal(err)
	}
	place := func(want bool) {
		t.Helper()
		ok, err := st.place(ctx)
		if err != nil || ok != want {
			t.Fatal(ok, err)
		}
	}
	beat("a", "v1")
	place(true)
	if _, err := st.db.Exec("UPDATE lksb_tasks SET state='stopped',provisioned=true WHERE id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	if err = st.action(ctx, p, task.ID, "start"); err != nil {
		t.Fatal(err)
	}
	offline("a")
	beat("b", "v2")
	place(false)
	beat("b", "v1")
	place(true)
	if _, err := st.db.Exec("UPDATE lksb_tasks SET state='removing',deleting=true WHERE id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	task, err = st.task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	next := func(node, op string) {
		t.Helper()
		n, operation, err := st.nextCleanup(ctx, task)
		if err != nil || n != node || op != operation {
			t.Fatalf("want %s/%s, got %s/%s: %v", node, op, n, operation, err)
		}
	}
	ack := func(node, op string) {
		t.Helper()
		if err := st.ackCleanup(ctx, task.ID, node, op); err != nil {
			t.Fatal(err)
		}
	}
	next("b", opDiscard)
	ack("b", opDiscard)
	next("b", opRemove)
	ack("b", opRemove)
	next("", opRemove)
	s := server{store: st}
	if err = s.reconcile(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := st.task(ctx, task.ID); err != nil || got.State != "removing" {
		t.Fatal(got, err)
	}
	beat("a", "v1")
	next("a", opRemove)
	ack("a", opRemove)
	next("", "")
	if err = s.reconcile(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := st.task(ctx, task.ID); err != nil || got.State != "deleted" {
		t.Fatal(got, err)
	}
}
