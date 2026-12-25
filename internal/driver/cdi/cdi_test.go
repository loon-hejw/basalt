package cdi

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAndResolveValidCDISpec(t *testing.T) {
	dir := t.TempDir()
	const spec = `{"cdiVersion":"0.6.0","kind":"nvidia.com/gpu","containerEdits":{"env":["NVIDIA_VISIBLE_DEVICES=void"],"deviceNodes":[{"path":"/dev/nvidiactl","type":"c","permissions":"rw"}],"mounts":[{"hostPath":"/usr/lib/x86_64-linux-gnu/libcuda.so.1","containerPath":"/usr/lib/x86_64-linux-gnu/libcuda.so.1","options":["ro","nosuid","nodev","bind"]}]},"devices":[{"name":"0","containerEdits":{"deviceNodes":[{"path":"/dev/nvidia0","type":"c","permissions":"rw"}]}}]}`
	if err := os.WriteFile(filepath.Join(dir, "nvidia.json"), []byte(spec), 0600); err != nil {
		t.Fatal(err)
	}
	reg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if edits, err := reg.Resolve([]string{"nvidia.com/gpu=0"}); err != nil || len(edits.DeviceNodes) != 2 || len(edits.Mounts) != 1 || len(edits.Env) != 1 {
		t.Fatalf("unexpected edits: %+v (%v)", edits, err)
	}
}

func TestCDIRejectsUnsafeSpecs(t *testing.T) {
	for _, tc := range []struct{ name, json string }{
		{"hooks", `{"cdiVersion":"0.6.0","kind":"nvidia.com/gpu","containerEdits":{"hooks":[{"hookName":"createContainer","path":"/usr/bin/nvidia-cdi-hook"}]},"devices":[{"name":"0"}]}`},
		{"writable_mount", `{"cdiVersion":"0.6.0","kind":"nvidia.com/gpu","containerEdits":{"mounts":[{"hostPath":"/usr/lib/libcuda.so","containerPath":"/usr/lib/libcuda.so","options":["rw","bind"]}]},"devices":[{"name":"0"}]}`},
		{"device_outside_dev", `{"cdiVersion":"0.6.0","kind":"nvidia.com/gpu","devices":[{"name":"0","containerEdits":{"deviceNodes":[{"path":"/etc/passwd"}]}}]}`},
		{"traversal", `{"cdiVersion":"0.6.0","kind":"nvidia.com/gpu","devices":[{"name":"0","containerEdits":{"mounts":[{"hostPath":"/usr/lib/../etc/shadow","containerPath":"/lib/x","options":["ro"]}]}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte(tc.json), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(dir); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
	if ValidDeviceID("bad") || ValidDeviceID("a/b/c=0") || ValidDeviceID("nvidia.com/gpu=../0") || !ValidDeviceID("nvidia.com/gpu=0") {
		t.Fatal("unexpected ValidDeviceID result")
	}
}
