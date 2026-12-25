package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
)

func TestPlacementMatchesBackendCapabilities(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	p := Principal{Tenant: "team", Owner: "user"}
	check(t, !(Report{Arch: "arm64", Runtime: "firecracker", Profiles: []string{"nfs"}, Kernel: "kernel", Template: "devel", CPUs: 2, Memory: 2048, StartSlots: 2}).valid(), "accepted worker without protocol")
	modern := Report{Protocol: workerProtocol, Arch: "arm64", Drivers: []string{driver.Container}, Backends: map[string]Offer{driver.Container: {Template: "oci-v1", Arch: "arm64", Profiles: []string{"local"}, OCI: true, Stages: true}}, CPUs: 2, Memory: 2048, StartSlots: 2}
	for k, r := range map[string]Report{"a": vmReport(), "b": modern} {
		check(t, r.valid(), r)
		must(t, st.heartbeat(ctx, k, r))
	}
	vm := mustSubmit(t, st, p, "vm", Spec{Storage: "nfs", CPUs: 1, Memory: 512})
	mustExec(t, st, "UPDATE lksb_tasks SET spec=spec - 'driver' WHERE id=$1", vm.ID)
	stage := mustSubmit(t, st, p, "stage", Spec{Driver: driver.Container, Kind: "stage", Image: "alpine", Args: []string{"true"}, CPUs: 1, Memory: 512})
	missing := mustSubmit(t, st, p, "offline", Spec{Driver: driver.Container, Storage: "local", CPUs: 1, Memory: 512})
	mustPlace(t, st, true)
	mustPlace(t, st, true)
	v := mustTask(t, st, vm.ID)
	check(t, v.Node == "a" && v.Kernel == "kernel" && v.Template == "devel", v)
	node, op, err := st.nextCleanup(ctx, v)
	check(t, err == nil && node == "a" && op == opRemove, node, op, err)
	c := mustTask(t, st, stage.ID)
	check(t, c.Node == "b" && c.Kernel == "" && c.Template == "oci-v1", c)
	mustPlace(t, st, false)
	check(t, mustTask(t, st, missing.ID).State == "queued", "placed unsupported offline source")
	must(t, st.claimStage(ctx, c.ID))
	err = st.claimStage(ctx, c.ID)
	check(t, err != nil && asAPIError(err).unknown, "replayed stage", err)
	modern.Drivers = []string{driver.Native}
	modern.Backends = map[string]Offer{driver.Native: {Template: "native-v1", Arch: "arm64", Profiles: []string{"local"}, Offline: true, Stages: true}}
	must(t, st.heartbeat(ctx, "b", modern))
	node, op, err = st.nextCleanup(ctx, c)
	check(t, err == nil && node == "" && op == opRemove, node, op, err)
}

func TestRemoteContainerDiskReservation(t *testing.T) {
	p := Principal{Tenant: "red", Owner: "builder"}
	var admitted Spec
	api := newFakeWorker(t, false, func(w http.ResponseWriter, r *http.Request) {
		var req Spec
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if err := new(server).admitPolicy(&req, p); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		admitted = req
		http.Error(w, "fixture queue is full", 429)
	})
	r := Remote{driver: driver.Container, http: api.Client(), url: api.URL, headers: make(http.Header)}
	s := driver.Spec{Args: []string{"npm", "ci"}, CacheProject: "web", CacheMounts: []cachemount.Mount{{Tool: "npm", Mode: "locked", Lockfile: "package-lock.json"}}}
	_, err := r.RunJob(t.Context(), s, driver.JobIO{})
	check(t, err != nil && strings.Contains(err.Error(), "429"), err)
	work := (Task{Tenant: p.Tenant, Owner: p.Owner, Spec: admitted}).workload()
	check(t, admitted.Disk == 3 && !admitted.DiskQuota && !work.RequiresDiskQuota(), work)
	s.DiskGiB = 2
	_, err = r.RunJob(t.Context(), s, driver.JobIO{})
	check(t, err != nil && strings.Contains(err.Error(), "read-only external cache"), err)
	s.CacheMounts[0].Mode = "readonly"
	_, err = r.RunJob(t.Context(), s, driver.JobIO{})
	check(t, err != nil && strings.Contains(err.Error(), "429"), err)
	work = (Task{Tenant: p.Tenant, Owner: p.Owner, Spec: admitted}).workload()
	check(t, admitted.Disk == 2 && admitted.DiskQuota && work.RequiresDiskQuota(), work)
}

func TestContainerQuotaPlacementAndLegacyBudget(t *testing.T) {
	ctx, st := t.Context(), testStore(t)
	p := Principal{Tenant: "red", Owner: "builder"}
	soft := Spec{Driver: driver.Container, Kind: "stage", Storage: "local", Disk: 3, CPUs: 1, Memory: 512, Args: []string{"true"}}
	must(t, new(server).admitPolicy(&soft, p))
	quota, locked := soft, soft
	ceiling := server{cfg: ServerConfig{PolicyCeiling: &policy.Policy{Version: 1, DiskGiB: 1}}}
	must(t, ceiling.admitPolicy(&quota, p))
	check(t, quota.Disk == 1 && quota.DiskQuota, quota)
	locked.CacheProject, locked.CacheMounts = "frontend", []cachemount.Mount{{Tool: "npm", Mode: "locked", Lockfile: "package-lock.json"}}
	err := ceiling.admitPolicy(&locked, p)
	check(t, err != nil && strings.Contains(err.Error(), "read-only external cache"), err)
	first, second := mustVal(st.submit(ctx, p, "quota", quota))(t), mustVal(st.submit(ctx, p, "before-rollout", soft))(t)
	report := vmReport()
	report.Drivers = []string{driver.Container}
	offer := Offer{Arch: report.Arch, Profiles: []string{"local"}, Template: "linux", Offline: true, Stages: true, Policy: true}
	report.Backends = map[string]Offer{driver.Container: offer}
	must(t, st.heartbeat(ctx, "a", report))
	mustPlace(t, st, true)
	second = mustTask(t, st, second.ID)
	check(t, second.Node == "a" && !second.workload().RequiresDiskQuota(), second)
	offer.DiskQuota = true
	report.Backends[driver.Container] = offer
	must(t, st.heartbeat(ctx, "b", report))
	mustPlace(t, st, true)
	first = mustTask(t, st, first.ID)
	check(t, first.Node == "b" && first.workload().RequiresDiskQuota(), first)
}

func TestPolicyCeilingFromAdmissionToWorker(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	received := make(chan command, 2)
	worker := newFakeWorker(t, true, func(w http.ResponseWriter, r *http.Request) {
		var cmd command
		if r.Method != http.MethodPost || r.URL.Path != "/internal/command" || decode(r.Body, &cmd) != nil {
			http.Error(w, "expected worker command", 400)
			return
		}
		received <- cmd
		jsonReply(w, 200, observation{State: taskstate.Running})
	})
	const token = "policy-admission-test"
	owner := Principal{Tenant: "acme", Owner: "ci", Permissions: []string{permissionManage, permissionExecute}}
	s := newTestServer(st, "b", worker, map[string]Principal{token: owner})
	api := s.routes()
	submit := func(key string, spec Spec) Task {
		t.Helper()
		rec := doAuthReq(api, http.MethodPost, "/v1/sandboxes", token, bytes.NewReader(mustVal(json.Marshal(spec))(t)), "Idempotency-Key", key)
		check(t, rec.Code == http.StatusAccepted, key, rec.Code, rec.Body.String())
		var task Task
		must(t, json.Unmarshal(rec.Body.Bytes(), &task))
		return task
	}
	must(t, st.heartbeat(ctx, "a", vmReportWith(func(r *Report, _ *Offer) { r.CPUs, r.Memory, r.StartSlots = 4, 4096, 4 })))
	base := Spec{Storage: "nfs", CPUs: 1, Memory: 512}
	unrestricted := base
	unrestricted.PolicyDigest = "forged-without-policy"
	legacy := submit("before-rollout", unrestricted)
	check(t, legacy.Spec.PolicyDigest == "", legacy.Spec.PolicyDigest)
	mustPlace(t, st, true)
	legacy = mustTask(t, st, legacy.ID)
	check(t, legacy.Node == "a" && legacy.Spec.Policy == nil && legacy.Spec.PolicyDigest == "", legacy)
	restored := legacy.workload()
	restored.PolicyDigest = "stale-worker-metadata"
	must(t, driver.ApplyPolicy(&restored))
	check(t, restored.PolicyDigest == "", restored.PolicyDigest)
	ceiling := policy.Policy{Version: 1, Network: "egress", AllowDomains: []string{"api.example.test", "cache.example.test"},
		DenyRead: []string{"/workspace/admin"}, PidsMax: 16, TimeoutSeconds: 20, MaxOutputBytes: 1024, AllowLandlock: true, Secrets: []string{"GITHUB"}}
	s.cfg.PolicyCeiling = &ceiling
	session, wantSession := submit("inherited", base), ceiling
	wantSession.AllowLandlock, wantSession.Secrets = false, nil
	stageSpec := base
	stageSpec.Kind, stageSpec.Args, stageSpec.PolicyDigest = "stage", []string{"sh", "-c", "true"}, "client-supplied"
	stageSpec.Policy = &policy.Policy{Version: 1, Network: "egress", AllowDomains: []string{"EXTRA.example.test", "API.EXAMPLE.TEST."},
		DenyRead: []string{"/workspace/stage", "/workspace/admin"}, PidsMax: 64, TimeoutSeconds: 5, MaxOutputBytes: 8192}
	stage := submit("stage", stageSpec)
	wantStage := policy.Policy{Version: 1, Network: "egress", AllowDomains: []string{"api.example.test"},
		DenyRead: []string{"/workspace/admin", "/workspace/stage"}, PidsMax: 16, TimeoutSeconds: 5, MaxOutputBytes: 1024}
	mustPlace(t, st, false)
	must(t, st.heartbeat(ctx, "b", vmReportWith(func(r *Report, o *Offer) { r.CPUs, r.Memory, r.StartSlots, o.Policy = 4, 4096, 4, true })))
	mustPlace(t, st, true)
	mustPlace(t, st, true)
	for _, tc := range []struct {
		task Task
		want policy.Policy
	}{{session, wantSession}, {stage, wantStage}} {
		digest := tc.want.Digest()
		check(t, reflect.DeepEqual(tc.task.Spec.Policy, &tc.want) && tc.task.Spec.PolicyDigest == digest, tc.task.Spec.Kind, tc.task.Spec.Policy)
		must(t, s.reconcile(ctx, tc.task.ID))
		cmd := <-received
		work := cmd.Task.workload()
		check(t, cmd.Op == opStart && cmd.Task.ID == tc.task.ID && cmd.Task.Node == "b" && work.Owner == owner.Owner && work.Tenant == owner.Tenant && work.PolicyDigest == digest && reflect.DeepEqual(work.Policy, &tc.want), cmd)
		must(t, driver.ApplyPolicy(&work))
		check(t, work.PolicyDigest == digest, work.PolicyDigest)
	}
}

func TestWritableImagePlacementRequiresMatchingCapabilities(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	p := Principal{Tenant: "tenant", Owner: "owner"}
	spec := Spec{Driver: driver.Container, Kind: "session", Image: "fixture:dev", WritableRoot: true}
	must(t, new(server).admitPolicy(&spec, p))
	check(t, spec.DiskQuota && spec.Disk == 8, spec)
	task := mustVal(st.submit(ctx, p, "writable-image", spec))(t)
	r := vmReport()
	r.Drivers = []string{driver.Container}
	offer := Offer{Arch: r.Arch, Profiles: []string{"local"}, OCI: true, Template: "userns"}
	for i := range 3 {
		r.Backends = map[string]Offer{driver.Container: offer}
		must(t, st.heartbeat(ctx, "a", r))
		mustPlace(t, st, i == 2)
		if i == 0 {
			offer.DiskQuota = true
		} else {
			offer.WritableRoot = true
		}
	}
	actual := mustTask(t, st, task.ID)
	check(t, actual.Node == "a" && actual.workload().RequiresDiskQuota(), actual)
}

func TestPackageManagementRequiresOwnerGrantAndManagePermission(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	worker := newFakeWorker(t, true, func(w http.ResponseWriter, r *http.Request) {
		var cmd command
		if err := decode(r.Body, &cmd); err != nil || cmd.Op != opCall || cmd.Tool.Op != rpc.OpInstall || strings.Join(cmd.Tool.Args, " ") != "curl" {
			t.Error("unexpected package command", cmd, err)
		}
		jsonReply(w, 200, observation{State: taskstate.Running, Result: &rpc.Result{Stdout: "installed"}})
	})
	owner := Principal{Tenant: "red", Owner: "builder", Permissions: []string{permissionManage}}
	s := newTestServer(st, "a", worker, map[string]Principal{
		"owner": owner,
		"tools": {Tenant: owner.Tenant, Owner: owner.Owner, Permissions: []string{permissionExecute}},
		"other": {Tenant: "blue", Owner: "builder", Permissions: []string{permissionManage}},
	})
	must(t, st.heartbeat(ctx, "a", vmReportWith(func(_ *Report, o *Offer) { o.WritableRoot, o.PackageInstall = true, true })))
	spec := Spec{Storage: "nfs", Image: "fixture:dev", WritableRoot: true, AllowPackageInstall: true}
	must(t, s.admitPolicy(&spec, owner))
	task := mustVal(st.submit(ctx, owner, "pkg", spec))(t)
	mustPlace(t, st, true)
	must(t, st.transition(ctx, mustTask(t, st, task.ID), taskstate.Running, ""))
	api := s.routes()
	for _, tc := range []struct {
		token, path, body string
		code              int
	}{
		{"tools", "/install", `{"packages":["curl"]}`, 403},
		{"other", "/install", `{"packages":["curl"]}`, 404},
		{"owner", "/install", `{"packages":["-y"]}`, 400},
		{"tools", "/call", `{"op":"install-packages","args":["curl"]}`, 400},
		{"owner", "/install", `{"packages":["curl"]}`, 200},
	} {
		w := doAuthReq(api, "POST", "/v1/sandboxes/"+task.ID+tc.path, tc.token, strings.NewReader(tc.body))
		check(t, w.Code == tc.code, tc.token, tc.path, w.Code, w.Body.String())
	}
}

func TestStageFinishesWithFreshIdleDeadline(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	st.limits.IdleSeconds = 10
	owner := Principal{Tenant: "t", Owner: "u"}
	spec := Spec{Kind: "stage", Storage: "nfs", Args: []string{"build"}}
	task := mustSubmit(t, st, owner, "long-stage", spec)
	mustExec(t, st, "UPDATE lksb_tasks SET state='running',node_id='a' WHERE id=$1", task.ID)
	must(t, st.heartbeat(ctx, "a", vmReport(task.ID)))
	worker := newFakeWorker(t, false, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			cmd, err := rpc.ReadStageCommand(w, r)
			if err != nil || cmd.Stdin == nil {
				t.Error("expected forwarded stage stdin", err)
				return
			}
			if b, err := io.ReadAll(cmd.Stdin); err != nil || string(b) != "stage input" {
				t.Error("forwarded stdin", string(b), err)
			}
			if _, err := st.db.Exec("UPDATE lksb_tasks SET last_used=now()-interval '1 minute' WHERE id=$1", task.ID); err != nil {
				t.Error(err)
			}
		}
		io.WriteString(w, "stage")
	})
	s := newTestServer(st, "a", worker, nil)
	request := func(method string, body io.Reader) *http.Request {
		r := httptest.NewRequest(method, "/stage", body)
		r.SetPathValue("id", task.ID)
		return r
	}
	cmd, _ := json.Marshal(rpc.StageCommand{Args: spec.Args})
	body, mime, err := (rpc.StageCommand{Args: spec.Args, Stdin: strings.NewReader("stage input")}).RequestBody()
	must(t, err)
	post := request("POST", body)
	post.Header.Set("Content-Type", mime)
	must(t, s.stage(httptest.NewRecorder(), post, owner))
	check(t, !mustVal(st.idle(ctx, task.ID))(t), "stage expired at completion")
	must(t, s.stage(httptest.NewRecorder(), request("GET", nil), owner))
	replay := s.stage(httptest.NewRecorder(), request("POST", bytes.NewReader(cmd)), owner)
	check(t, replay != nil && asAPIError(replay).unknown, "expected single-use stage claim", replay)
	upload := request("PUT", nil)
	upload.ContentLength = (int64(task.Spec.Disk) << 30) + 1
	requireCode(t, s.stage(httptest.NewRecorder(), upload, owner), 413)
}

func TestRecoverSessionIntermediateStates(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	task := mustSubmit(t, st, Principal{Tenant: "team", Owner: "user"}, "recover", Spec{Driver: driver.Container})
	for _, row := range []struct{ phase, from, worker, failure, want string }{
		{"starting", "", "created", "start failed", "removing"},
		{"recovery", "starting", "created", "", "starting"},
		{"recovery", "stopping", "sync-pending", "upload pending", "stopping"},
		{"stopping", "", "stopped", "", "stopped"},
	} {
		t.Run(row.phase+"-"+row.worker, func(t *testing.T) {
			mustExec(t, st, "UPDATE lksb_tasks SET state=$1,recovery_from=$2,node_id='a' WHERE id=$3", row.phase, row.from, task.ID)
			worker := newFakeWorker(t, false, func(w http.ResponseWriter, r *http.Request) {
				jsonReply(w, 200, observation{State: row.worker, Error: row.failure})
			})
			must(t, newTestServer(st, "a", worker, nil).reconcile(ctx, task.ID))
			check(t, mustTask(t, st, task.ID).State == row.want, row.want)
		})
	}
}

func TestRemoteFractionalCPUAndNetworkAdmission(t *testing.T) {
	var admitted Spec
	api := newFakeWorker(t, false, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&admitted); err != nil {
			t.Error(err)
		}
		http.Error(w, "fixture capacity limit", 429)
	})
	r := Remote{driver: driver.Container, http: api.Client(), url: api.URL, headers: make(http.Header)}
	s := driver.Spec{CPUs: .5, Args: []string{"true"}}
	_, err := r.RunJob(t.Context(), s, driver.JobIO{})
	check(t, err != nil && strings.Contains(err.Error(), "429") && admitted.CPUs == .5 && admitted.Network == driver.NetNone, admitted, err)
	r.driver = driver.MicroVM
	_, err = r.RunJob(context.Background(), s, driver.JobIO{})
	check(t, err != nil && strings.Contains(err.Error(), "integral"), err)
}

func TestMigrationAndDeletionRequireMatchingRuntimeAndHolders(t *testing.T) {
	st, ctx := testStore(t), t.Context()
	p := Principal{Tenant: "t", Owner: "u"}
	beat := func(node, version string) {
		t.Helper()
		o := Offer{Arch: "arm64", Template: version, Profiles: []string{"shared"}, Offline: true}
		must(t, st.heartbeat(ctx, node, Report{Protocol: workerProtocol, Arch: o.Arch, Drivers: []string{driver.Native}, Backends: map[string]Offer{driver.Native: o}, CPUs: 4, Memory: 4096, StartSlots: 1}))
	}
	task := mustSubmit(t, st, p, "move", Spec{Driver: driver.Native, Storage: "shared"})
	beat("a", "v1")
	mustPlace(t, st, true)
	mustExec(t, st, "UPDATE lksb_tasks SET state='stopped',provisioned=true WHERE id=$1", task.ID)
	must(t, st.action(ctx, p, task.ID, "start"))
	mustExec(t, st, "UPDATE lksb_nodes SET seen=now()-interval '1 hour' WHERE id='a'")
	beat("b", "v2")
	mustPlace(t, st, false)
	beat("b", "v1")
	mustPlace(t, st, true)
	mustExec(t, st, "UPDATE lksb_tasks SET state='removing',deleting=true WHERE id=$1", task.ID)
	task = mustTask(t, st, task.ID)
	next := func(node, op string) {
		t.Helper()
		n, operation, err := st.nextCleanup(ctx, task)
		check(t, err == nil && n == node && op == operation, node, op, n, operation, err)
	}
	next("b", opDiscard)
	must(t, st.ackCleanup(ctx, task.ID, "b", opDiscard))
	next("b", opRemove)
	must(t, st.ackCleanup(ctx, task.ID, "b", opRemove))
	next("", opRemove)
	s := server{store: st}
	must(t, s.reconcile(ctx, task.ID))
	check(t, mustTask(t, st, task.ID).State == "removing", "retired before holder ack")
	beat("a", "v1")
	next("a", opRemove)
	must(t, st.ackCleanup(ctx, task.ID, "a", opRemove))
	next("", "")
	must(t, s.reconcile(ctx, task.ID))
	check(t, mustTask(t, st, task.ID).State == "deleted", "expected deleted")
}
