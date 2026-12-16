package cluster

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/policy"
)

func TestRemoteContainerDiskReservation(t *testing.T) {
	p := Principal{Tenant: "red", Owner: "builder"}
	var admitted Spec
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	}))
	defer api.Close()
	r := Remote{driver: driver.Container, http: api.Client(), url: api.URL, headers: make(http.Header)}
	s := driver.Spec{Args: []string{"npm", "ci"}, CacheProject: "web", CacheMounts: []cachemount.Mount{{Tool: "npm", Mode: "locked", Lockfile: "package-lock.json"}}}
	if _, err := r.RunJob(t.Context(), s, driver.JobIO{}); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("default cached stage: %v", err)
	}
	if work := (Task{Tenant: p.Tenant, Owner: p.Owner, Spec: admitted}).workload(); admitted.Disk != 3 || admitted.DiskQuota || work.RequiresDiskQuota() {
		t.Fatalf("default transfer budget became a filesystem quota: %+v", work)
	}
	s.DiskGiB = 2
	if _, err := r.RunJob(t.Context(), s, driver.JobIO{}); err == nil || !strings.Contains(err.Error(), "read-only external cache") {
		t.Fatalf("writable external cache with explicit disk: %v", err)
	}
	s.CacheMounts[0].Mode = "readonly"
	if _, err := r.RunJob(t.Context(), s, driver.JobIO{}); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("hard quota with readonly cache: %v", err)
	}
	if work := (Task{Tenant: p.Tenant, Owner: p.Owner, Spec: admitted}).workload(); admitted.Disk != 2 || !admitted.DiskQuota || !work.RequiresDiskQuota() {
		t.Fatalf("explicit quota lost in worker assignment: %+v", work)
	}
}

func TestContainerQuotaPlacementAndLegacyBudget(t *testing.T) {
	ctx := t.Context()
	st := testStore(t)
	p := Principal{Tenant: "red", Owner: "builder"}
	// This is the unmarked 3 GiB transfer budget emitted by older Pipeline clients.
	soft := Spec{Driver: driver.Container, Kind: "stage", Storage: "local", Disk: 3, CPUs: 1, Memory: 512, Args: []string{"true"}}
	if err := new(server).admitPolicy(&soft, p); err != nil {
		t.Fatal(err)
	}
	quota := soft
	ceiling := server{cfg: ServerConfig{PolicyCeiling: &policy.Policy{Version: 1, DiskGiB: 1}}}
	if err := ceiling.admitPolicy(&quota, p); err != nil || quota.Disk != 1 || !quota.DiskQuota {
		t.Fatalf("apply disk policy to transfer budget: %+v, %v", quota, err)
	}
	locked := soft
	locked.CacheProject = "frontend"
	locked.CacheMounts = []cachemount.Mount{{Tool: "npm", Mode: "locked", Lockfile: "package-lock.json"}}
	if err := ceiling.admitPolicy(&locked, p); err == nil || !strings.Contains(err.Error(), "read-only external cache") {
		t.Fatalf("writable cache admitted under mandatory quota: %v", err)
	}
	first, err := st.submit(ctx, p, "quota", quota)
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.submit(ctx, p, "before-rollout", soft)
	if err != nil {
		t.Fatal(err)
	}
	report := vmReport()
	report.Drivers = []string{driver.Container}
	offer := Offer{Arch: report.Arch, Profiles: []string{"local"}, Template: "linux", Offline: true, Stages: true, Policy: true}
	report.Backends = map[string]Offer{driver.Container: offer}
	if err = st.heartbeat(ctx, "a", report); err != nil {
		t.Fatal(err)
	}
	if placed, e := st.place(ctx); e != nil || !placed {
		t.Fatal(placed, e)
	}
	second, err = st.task(ctx, second.ID)
	if err != nil || second.Node != "a" || second.workload().RequiresDiskQuota() {
		t.Fatalf("legacy disk reservation: %+v %v", second, err)
	}
	offer.DiskQuota = true
	report.Backends[driver.Container] = offer
	if err = st.heartbeat(ctx, "b", report); err != nil {
		t.Fatal(err)
	}
	if placed, e := st.place(ctx); e != nil || !placed {
		t.Fatal(placed, e)
	}
	first, err = st.task(ctx, first.ID)
	if err != nil || first.Node != "b" || !first.workload().RequiresDiskQuota() {
		t.Fatalf("quota assignment: %+v %v", first, err)
	}
}
