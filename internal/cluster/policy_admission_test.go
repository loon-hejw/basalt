package cluster

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/policy"
)

func TestPolicyCeilingFromAdmissionToWorker(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	received := make(chan command, 2)
	worker := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var cmd command
		if r.Method != http.MethodPost || r.URL.Path != "/internal/command" || decode(r.Body, &cmd) != nil {
			http.Error(w, "expected worker command", 400)
			return
		}
		received <- cmd
		jsonReply(w, 200, observation{State: taskstate.Running})
	}))
	defer worker.Close()
	const token = "policy-admission-test"
	owner := Principal{Tenant: "acme", Owner: "ci", Permissions: []string{permissionManage, permissionExecute}}
	s := &server{store: st, clients: map[string]*http.Client{"b": worker.Client()}, cfg: ServerConfig{
		Workers: map[string]string{"b": worker.URL}, Credentials: map[string]Principal{fmt.Sprintf("%x", sha256.Sum256([]byte(token))): owner},
	}}
	api := s.routes()
	submit := func(key string, spec Spec) Task {
		t.Helper()
		body, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/sandboxes", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("admit %s: %d %s", key, rec.Code, rec.Body.String())
		}
		var task Task
		if err = json.Unmarshal(rec.Body.Bytes(), &task); err != nil {
			t.Fatal(err)
		}
		return task
	}
	report := vmReport()
	report.CPUs, report.Memory, report.StartSlots = 4, 4096, 4
	if err := st.heartbeat(ctx, "a", report); err != nil {
		t.Fatal(err)
	}
	// An existing task from before policy rollout must still fit this worker's original offer.
	base := Spec{Storage: "nfs", CPUs: 1, Memory: 512}
	unrestricted := base
	unrestricted.PolicyDigest = "forged-without-policy"
	legacy := submit("before-rollout", unrestricted)
	if legacy.Spec.PolicyDigest != "" {
		t.Fatalf("admission trusted a digest without a policy: %s", legacy.Spec.PolicyDigest)
	}
	if ok, err := st.place(ctx); err != nil || !ok {
		t.Fatalf("legacy placement: %v %v", ok, err)
	}
	legacy, err := st.task(ctx, legacy.ID)
	if err != nil || legacy.Node != "a" || legacy.Spec.Policy != nil || legacy.Spec.PolicyDigest != "" {
		t.Fatal(legacy, err)
	}
	// Nodes may restore assignments written before the controller cleared untrusted metadata.
	restored := legacy.workload()
	restored.PolicyDigest = "stale-worker-metadata"
	if err := driver.ApplyPolicy(&restored); err != nil || restored.PolicyDigest != "" {
		t.Fatalf("worker retained a digest without a policy: %q, %v", restored.PolicyDigest, err)
	}

	ceiling := policy.Policy{Version: 1, Network: "egress", AllowDomains: []string{"api.example.test", "cache.example.test"},
		DenyRead: []string{"/workspace/admin"}, PidsMax: 16, TimeoutSeconds: 20, MaxOutputBytes: 1024,
		AllowLandlock: true, Secrets: []string{"GITHUB"}}
	s.cfg.PolicyCeiling = &ceiling
	session := submit("inherited", base)
	wantSession := ceiling
	wantSession.AllowLandlock = false
	wantSession.Secrets = nil

	stageSpec := base
	stageSpec.Kind, stageSpec.Args = "stage", []string{"sh", "-c", "true"}
	stageSpec.Policy = &policy.Policy{Version: 1, Network: "egress", AllowDomains: []string{"EXTRA.example.test", "API.EXAMPLE.TEST."},
		DenyRead: []string{"/workspace/stage", "/workspace/admin"}, PidsMax: 64, TimeoutSeconds: 5, MaxOutputBytes: 8192}
	stageSpec.PolicyDigest = "client-supplied"
	stage := submit("stage", stageSpec)
	wantStage := policy.Policy{Version: 1, Network: "egress", AllowDomains: []string{"api.example.test"},
		DenyRead: []string{"/workspace/admin", "/workspace/stage"}, PidsMax: 16, TimeoutSeconds: 5, MaxOutputBytes: 1024}
	if ok, err := st.place(ctx); err != nil || ok {
		t.Fatalf("older worker with free capacity accepted a restricted task: %v %v", ok, err)
	}

	offer := report.Backends[driver.MicroVM]
	offer.Policy = true
	report.Backends[driver.MicroVM] = offer
	if err := st.heartbeat(ctx, "b", report); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if ok, err := st.place(ctx); err != nil || !ok {
			t.Fatalf("policy-capable worker did not receive both tasks: %v %v", ok, err)
		}
	}
	for _, tc := range []struct {
		task Task
		want policy.Policy
	}{{session, wantSession}, {stage, wantStage}} {
		digest := tc.want.Digest()
		if !reflect.DeepEqual(tc.task.Spec.Policy, &tc.want) || tc.task.Spec.PolicyDigest != digest {
			t.Fatalf("admitted %s policy = %+v (%s), want %+v (%s)", tc.task.Spec.Kind, tc.task.Spec.Policy, tc.task.Spec.PolicyDigest, tc.want, digest)
		}
		if err := s.reconcile(ctx, tc.task.ID); err != nil {
			t.Fatal(err)
		}
		var cmd command
		select {
		case cmd = <-received:
		default:
			t.Fatalf("no worker command for %s", tc.task.ID)
		}
		work := cmd.Task.workload()
		if cmd.Op != opStart || cmd.Task.ID != tc.task.ID || cmd.Task.Node != "b" || work.Owner != owner.Owner || work.Tenant != owner.Tenant ||
			work.PolicyDigest != digest || !reflect.DeepEqual(work.Policy, &tc.want) {
			t.Fatalf("unexpected %s assignment: %+v", tc.task.Spec.Kind, cmd)
		}
		if err := driver.ApplyPolicy(&work); err != nil || work.PolicyDigest != digest {
			t.Fatalf("worker normalization: %s, %v", work.PolicyDigest, err)
		}
	}
}
