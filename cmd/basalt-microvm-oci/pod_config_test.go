package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/ocispec"
)

func TestParseAnnotationsAndRoles(t *testing.T) {
	meta, err := ParseAnnotations("pod-1", map[string]string{
		criContainerTypeAnnotation: "sandbox",
		policyAnnotation:           `{"version":1,"network":"egress","allow_domains":["example.com"]}`,
		previewPortsAnnotation:     `[3000, 8080]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Role != RoleSandbox || meta.SandboxID != "pod-1" || meta.Policy == nil || len(meta.PreviewPorts) != 2 {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	cmeta, err := ParseAnnotations("ctr-1", map[string]string{
		criContainerTypeAnnotation: "container",
		criSandboxIDAnnotation:     "pod-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cmeta.Role != RoleContainer || cmeta.SandboxID != "pod-1" {
		t.Fatalf("unexpected container meta: %+v", cmeta)
	}

	for _, bad := range []map[string]string{
		{criContainerTypeAnnotation: "container"},
		{criContainerTypeAnnotation: "unknown"},
		{policyAnnotation: `{invalid json`},
		{previewPortsAnnotation: `[70000]`},
	} {
		if _, err := ParseAnnotations("ctr-2", bad); err == nil {
			t.Fatalf("expected error for annotations %v", bad)
		}
	}
}

func TestExtractBlockDevices(t *testing.T) {
	good := &ocispec.Bundle{
		Linux: &ocispec.Linux{
			Devices: []ocispec.Device{
				{Path: "/dev/null", Type: "c"},
				{Path: "/dev/vdb", Type: "b"},
			},
		},
	}
	devs, err := ExtractBlockDevices(good)
	if err != nil || len(devs) != 1 || devs[0] != "/dev/vdb" {
		t.Fatalf("got devs=%v err=%v", devs, err)
	}

	bad := &ocispec.Bundle{
		Linux: &ocispec.Linux{
			Devices: []ocispec.Device{{Path: "/etc/passwd", Type: "b"}},
		},
	}
	if _, err := ExtractBlockDevices(bad); err == nil {
		t.Fatal("expected non-/dev block device to fail")
	}
}

func TestPodStoreAndOCIState(t *testing.T) {
	store := PodStore{Root: t.TempDir()}
	pod := PodRecord{ID: "pod-1", TaskID: "0123456789abcdef01234567", ToolsSock: "/run/t.sock", CreatedAt: time.Now().UTC()}
	if err := store.SavePod(pod); err != nil {
		t.Fatal(err)
	}
	gotPod, err := store.LoadPod("pod-1")
	if err != nil || gotPod.TaskID != pod.TaskID {
		t.Fatalf("LoadPod: %+v %v", gotPod, err)
	}
	ctr := ContainerRecord{ID: "ctr-1", SandboxID: "pod-1", Role: RoleContainer, Status: "running", PID: 42, Bundle: "/run/bundle"}
	if err := store.SaveContainer(ctr); err != nil {
		t.Fatal(err)
	}
	list, err := store.ListContainers()
	if err != nil || len(list) != 1 {
		t.Fatalf("ListContainers: %v %v", list, err)
	}
	raw, err := json.Marshal(list[0].OCIState())
	if err != nil {
		t.Fatal(err)
	}
	var st OCIState
	if err := json.Unmarshal(raw, &st); err != nil || st.Version != "1.1.0" || st.Status != "running" || st.ID != "ctr-1" {
		t.Fatalf("unexpected OCI state: %s (%v)", raw, err)
	}
	if err := store.DeleteContainer("ctr-1"); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePod("pod-1"); err != nil {
		t.Fatal(err)
	}
}
