package sandboxfile

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/driver"
)

func TestParseValidateAndConvert(t *testing.T) {
	raw := []byte(`
version: 1
name: py-agent
image: alpine:3.20
driver: auto
resources:
  cpus: 2
  memory_mib: 1024
  disk_gib: 4
working_dir: /workspace
env:
  - PYTHONUNBUFFERED=1
packages:
  - jq
preview_ports: [3000, 8080]
snapshot_memory: true
ttl_seconds: 3600
policy:
  version: 1
  network: egress
  allow_domains: ["pypi.org"]
`)
	f, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !f.AllowPackageInstall || !f.WritableRoot {
		t.Fatal("packages should imply writable_root and allow_package_install")
	}
	if got := f.ResolveDriver("darwin", "arm64", false, true); got != driver.MicroVM {
		t.Fatalf("darwin arm64 with VZ: got %q", got)
	}
	if got := f.ResolveDriver("darwin", "arm64", false, false); got != driver.Native {
		t.Fatalf("darwin without VZ: got %q", got)
	}
	if got := f.ResolveDriver("linux", "amd64", true, false); got != driver.MicroVM {
		t.Fatalf("linux with KVM: got %q", got)
	}
	if got := f.ResolveDriver("linux", "amd64", false, false); got != driver.Container {
		t.Fatalf("linux without KVM: got %q", got)
	}

	spec, err := f.ToDriverSpec(driver.MicroVM)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Network != driver.NetEgress || spec.CPUs != 2 || spec.MemoryMiB != 1024 || len(spec.Policy.AllowPreviewPorts) != 2 {
		t.Fatalf("unexpected spec: %+v", spec)
	}

	tmplJSON, err := f.ToTemplateJSON("v2")
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(tmplJSON, &parsed); err != nil || parsed["version"] != "v2" || parsed["snapshot_memory"] != true {
		t.Fatalf("unexpected template json: %s (%v)", tmplJSON, err)
	}

	k8sYAML, err := f.ToK8sTemplateYAML("tenant-a", "v2")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(k8sYAML), "runtimeClassName: basalt-microvm") || !strings.Contains(string(k8sYAML), "namespace: tenant-a") {
		t.Fatalf("unexpected k8s yaml:\n%s", k8sYAML)
	}
}

func TestParseRejectsInvalidSandboxfiles(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"bad_version", "version: 2\nname: a\n"},
		{"unknown_field", "version: 1\nname: a\nunknown_key: true\n"},
		{"bad_name", "version: 1\nname: ../escape\n"},
		{"bad_driver", "version: 1\nname: a\ndriver: qemu\n"},
		{"bad_port", "version: 1\nname: a\npreview_ports: [99999]\n"},
		{"snapshot_on_container", "version: 1\nname: a\ndriver: container\nsnapshot_memory: true\n"},
		{"relative_workdir", "version: 1\nname: a\nworking_dir: relative/path\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.body)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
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
