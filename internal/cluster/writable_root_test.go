package cluster

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
)

func TestWritableImagePlacementRequiresMatchingCapabilities(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	p := Principal{Tenant: "tenant", Owner: "owner"}
	spec := Spec{Driver: driver.Container, Kind: "session", Image: "fixture:dev", WritableRoot: true}
	if err := new(server).admitPolicy(&spec, p); err != nil {
		t.Fatal(err)
	}
	if !spec.DiskQuota || spec.Disk != 8 {
		t.Fatal("missing default tenant quota", spec)
	}
	task, err := st.submit(ctx, p, "writable-image", spec)
	if err != nil {
		t.Fatal(err)
	}
	r := vmReport()
	r.Drivers = []string{driver.Container}
	offer := Offer{Arch: r.Arch, Profiles: []string{"local"}, OCI: true, Template: "userns"}
	for i := range 3 {
		r.Backends = map[string]Offer{driver.Container: offer}
		if err = st.heartbeat(ctx, "a", r); err != nil {
			t.Fatal(err)
		}
		placed, err := st.place(ctx)
		if err != nil || placed != (i == 2) {
			t.Fatal("incompatible offer accepted or capable worker rejected", i, placed, err)
		}
		if i == 0 {
			offer.DiskQuota = true
		} else {
			offer.WritableRoot = true
		}
	}
	actual, err := st.task(ctx, task.ID)
	if err != nil || actual.Node != "a" || !actual.workload().RequiresDiskQuota() {
		t.Fatal(actual, err)
	}
}

func TestPackageManagementRequiresOwnerGrantAndManagePermission(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	worker := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var cmd command
		if err := decode(r.Body, &cmd); err != nil || cmd.Op != opCall || cmd.Tool.Op != rpc.OpInstall || strings.Join(cmd.Tool.Args, " ") != "curl" {
			t.Error("unexpected package command", cmd, err)
		}
		jsonReply(w, 200, observation{State: taskstate.Running, Result: &rpc.Result{Stdout: "installed"}})
	}))
	defer worker.Close()
	owner := Principal{Tenant: "red", Owner: "builder", Permissions: []string{permissionManage}}
	tokens := map[string]Principal{
		"owner": owner, "tools": {Tenant: owner.Tenant, Owner: owner.Owner, Permissions: []string{permissionExecute}},
		"other": {Tenant: "blue", Owner: "builder", Permissions: []string{permissionManage}},
	}
	cfg := ServerConfig{Credentials: map[string]Principal{}, Workers: map[string]string{"a": worker.URL}}
	for k, p := range tokens {
		cfg.Credentials[fmt.Sprintf("%x", sha256.Sum256([]byte(k)))] = p
	}
	s := &server{store: st, clients: map[string]*http.Client{"a": worker.Client()}, cfg: cfg}
	report := vmReport()
	offer := report.Backends[driver.MicroVM]
	offer.WritableRoot, offer.PackageInstall = true, true
	report.Backends[driver.MicroVM] = offer
	if err := st.heartbeat(ctx, "a", report); err != nil {
		t.Fatal(err)
	}
	spec := Spec{Storage: "nfs", Image: "fixture:dev", WritableRoot: true, AllowPackageInstall: true}
	if err := s.admitPolicy(&spec, owner); err != nil {
		t.Fatal(err)
	}
	task, err := st.submit(ctx, owner, "pkg", spec)
	if err != nil {
		t.Fatal(err)
	}
	if placed, err := st.place(ctx); err != nil || !placed {
		t.Fatal("placement", err)
	}
	task, err = st.task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.transition(ctx, task, taskstate.Running, ""); err != nil {
		t.Fatal(err)
	}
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
		req := httptest.NewRequest("POST", "/v1/sandboxes/"+task.ID+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, req)
		if w.Code != tc.code {
			t.Fatalf("%s %s returned %d: %s", tc.token, tc.path, w.Code, w.Body.String())
		}
	}
}
