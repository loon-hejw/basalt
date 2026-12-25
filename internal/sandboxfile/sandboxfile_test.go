package sandboxfile

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/driver"
)

func TestParseValidateAndConvert(t *testing.T) {
	f, err := Parse([]byte("version: 1\nname: py-agent\nimage: alpine:3.20\ndriver: auto\nresources:\n  cpus: 2\n  memory_mib: 1024\n  disk_gib: 4\nworking_dir: /workspace\nenv:\n  - PYTHONUNBUFFERED=1\npackages:\n  - jq\npreview_ports: [3000, 8080]\nsnapshot_memory: true\nttl_seconds: 3600\npolicy:\n  version: 1\n  network: egress\n  allow_domains: [\"pypi.org\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !f.AllowPackageInstall || !f.WritableRoot {
		t.Fatal("packages should imply writable_root and allow_package_install")
	}
	for _, tc := range []struct {
		os, arch string
		kvm, vz  bool
		want     string
	}{
		{"darwin", "arm64", false, true, driver.MicroVM},
		{"darwin", "arm64", false, false, driver.Native},
		{"linux", "amd64", true, false, driver.MicroVM},
		{"linux", "amd64", false, false, driver.Container},
	} {
		if got := f.ResolveDriver(tc.os, tc.arch, tc.kvm, tc.vz); got != tc.want {
			t.Fatalf("ResolveDriver(%+v) = %q, want %q", tc, got, tc.want)
		}
	}
	spec, err := f.ToDriverSpec(driver.MicroVM)
	if err != nil || spec.Network != driver.NetEgress || spec.CPUs != 2 || spec.MemoryMiB != 1024 || len(spec.Policy.AllowPreviewPorts) != 2 {
		t.Fatalf("unexpected spec: %+v (%v)", spec, err)
	}
	tmplJSON, err := f.ToTemplateJSON("v2")
	var parsed map[string]any
	if err != nil || json.Unmarshal(tmplJSON, &parsed) != nil || parsed["version"] != "v2" || parsed["snapshot_memory"] != true {
		t.Fatalf("unexpected template json: %s (%v)", tmplJSON, err)
	}
	k8sYAML, err := f.ToK8sTemplateYAML("tenant-a", "v2")
	if err != nil || !strings.Contains(string(k8sYAML), "runtimeClassName: basalt-microvm") || !strings.Contains(string(k8sYAML), "namespace: tenant-a") {
		t.Fatalf("unexpected k8s yaml:\n%s (%v)", k8sYAML, err)
	}
}

func TestParseRejectsInvalidSandboxfiles(t *testing.T) {
	for name, body := range map[string]string{
		"bad_version":           "version: 2\nname: a\n",
		"unknown_field":         "version: 1\nname: a\nunknown_key: true\n",
		"bad_name":              "version: 1\nname: ../escape\n",
		"bad_driver":            "version: 1\nname: a\ndriver: qemu\n",
		"bad_port":              "version: 1\nname: a\npreview_ports: [99999]\n",
		"snapshot_on_container": "version: 1\nname: a\ndriver: container\nsnapshot_memory: true\n",
		"relative_workdir":      "version: 1\nname: a\nworking_dir: relative/path\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(body)); err == nil {
				t.Fatalf("expected error for %s", name)
			}
		})
	}
}

func TestBuiltinTemplatesValidate(t *testing.T) {
	for _, name := range []string{"code-interpreter", "browser", "desktop", "safe-dind"} {
		t.Run(name, func(t *testing.T) {
			f, _, err := Load("../../templates/" + name + "/Sandboxfile")
			if err != nil {
				t.Fatalf("load template %s: %v", name, err)
			}
			if _, err := f.ToTemplateJSON("v1"); err != nil {
				t.Fatalf("template json %s: %v", name, err)
			}
			if _, err := f.ToK8sTemplateYAML("default", "v1"); err != nil {
				t.Fatalf("k8s yaml %s: %v", name, err)
			}
		})
	}
}
