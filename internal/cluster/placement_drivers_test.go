package cluster

import (
	"testing"

	"github.com/hejw/basalt/internal/driver"
)

func vmReport(live ...string) Report {
	offer := Offer{Arch: "arm64", Template: "devel", Profiles: []string{"nfs"}, Offline: true, OCI: true, Stages: true}
	return Report{Protocol: workerProtocol, Arch: offer.Arch, Runtime: "firecracker", Kernel: "kernel", Template: offer.Template, Drivers: []string{driver.MicroVM}, Backends: map[string]Offer{driver.MicroVM: offer}, CPUs: 2, Memory: 2048, StartSlots: 1, Live: live}
}

func TestPlacementMatchesBackendCapabilities(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	p := Principal{Tenant: "team", Owner: "user"}
	legacy := Report{Arch: "arm64", Runtime: "firecracker", Profiles: []string{"nfs"}, Kernel: "kernel", Template: "devel", CPUs: 2, Memory: 2048, StartSlots: 2}
	if legacy.valid() {
		t.Fatal("accepted a worker without a supported protocol")
	}
	modern := Report{Protocol: workerProtocol, Arch: "arm64", Drivers: []string{driver.Container}, Backends: map[string]Offer{driver.Container: {Template: "oci-v1", Arch: "arm64", Profiles: []string{"local"}, OCI: true, Stages: true}}, CPUs: 2, Memory: 2048, StartSlots: 2}
	for k, r := range map[string]Report{"a": vmReport(), "b": modern} {
		if !r.valid() {
			t.Fatal(r)
		}
		if err := st.heartbeat(ctx, k, r); err != nil {
			t.Fatal(err)
		}
	}
	submit := func(key string, s Spec) Task {
		t.Helper()
		if err := s.normalize(p); err != nil {
			t.Fatal(err)
		}
		task, err := st.submit(ctx, p, key, s)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	vm := submit("vm", Spec{Storage: "nfs", CPUs: 1, Memory: 512})
	if _, err := st.db.Exec("UPDATE lksb_tasks SET spec=spec - 'driver' WHERE id=$1", vm.ID); err != nil {
		t.Fatal(err)
	}
	stage := submit("stage", Spec{Driver: driver.Container, Kind: "stage", Image: "alpine", Args: []string{"true"}, CPUs: 1, Memory: 512})
	missing := submit("offline", Spec{Driver: driver.Container, Storage: "local", CPUs: 1, Memory: 512})
	for i := 0; i < 2; i++ {
		placed, err := st.place(ctx)
		if !placed || err != nil {
			t.Fatal(placed, err)
		}
	}
	v, err := st.task(ctx, vm.ID)
	if err != nil || v.Node != "a" || v.Kernel != "kernel" || v.Template != "devel" {
		t.Fatal(v, err)
	}
	if node, op, err := st.nextCleanup(ctx, v); err != nil || node != "a" || op != opRemove {
		t.Fatal("legacy microVM retirement", node, op, err)
	}
	c, err := st.task(ctx, stage.ID)
	if err != nil || c.Node != "b" || c.Kernel != "" || c.Template != "oci-v1" {
		t.Fatal(c, err)
	}
	if placed, err := st.place(ctx); err != nil || placed {
		t.Fatal("placed unsupported offline source", placed, err)
	}
	if o, err := st.task(ctx, missing.ID); err != nil || o.State != "queued" {
		t.Fatal(o, err)
	}
	if err := st.claimStage(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.claimStage(ctx, c.ID); err == nil || !asAPIError(err).unknown {
		t.Fatal("replayed stage", err)
	}
	modern.Drivers = []string{driver.Native}
	modern.Backends = map[string]Offer{driver.Native: {Template: "native-v1", Arch: "arm64", Profiles: []string{"local"}, Offline: true, Stages: true}}
	if err := st.heartbeat(ctx, "b", modern); err != nil {
		t.Fatal(err)
	}
	if node, op, err := st.nextCleanup(ctx, c); err != nil || node != "" || op != opRemove {
		t.Fatal("cleanup used a different driver", node, err)
	}
}
