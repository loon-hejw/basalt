package ocispec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func minimalBundle(t *testing.T) (string, map[string]any) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "rootfs"), 0755); err != nil {
		t.Fatal(err)
	}
	spec := map[string]any{
		"ociVersion": "1.1.0",
		"root":       map[string]any{"path": "rootfs", "readonly": true},
		"process": map[string]any{
			"args": []string{"/bin/sh"},
			"cwd":  "/",
		},
		"linux": map[string]any{
			"namespaces": []map[string]any{
				{"type": "mount"},
				{"type": "pid"},
				{"type": "ipc"},
				{"type": "uts"},
				{"type": "network"},
				{"type": "user"},
			},
			"uidMappings": []map[string]any{{"containerID": 0, "hostID": 100000, "size": 65536}},
			"gidMappings": []map[string]any{{"containerID": 0, "hostID": 100000, "size": 65536}},
		},
	}
	return dir, spec
}

func writeSpec(t *testing.T, dir string, spec map[string]any) {
	t.Helper()
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestReadValidBundleAndK8sNS(t *testing.T) {
	dir, spec := minimalBundle(t)
	linux := spec["linux"].(map[string]any)
	linux["namespaces"] = []map[string]any{
		{"type": "mount"},
		{"type": "pid"},
		{"type": "ipc", "path": "/proc/1234/ns/ipc"},
		{"type": "uts", "path": "/proc/1234/ns/uts"},
		{"type": "network", "path": "/proc/1234/ns/net"},
		{"type": "user", "path": "/proc/1234/ns/user"},
	}
	writeSpec(t, dir, spec)
	b, _, err := Read(dir)
	if err != nil || b == nil {
		t.Fatalf("expected valid bundle, got err=%v", err)
	}
}

func TestReadRejectsSecurityOverrides(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{
			name: "hooks",
			mutate: func(s map[string]any) {
				s["hooks"] = map[string]any{"prestart": []any{map[string]any{"path": "/bin/true"}}}
			},
		},
		{
			name: "cap_sys_admin",
			mutate: func(s map[string]any) {
				s["process"].(map[string]any)["capabilities"] = map[string]any{"effective": []string{"CAP_SYS_ADMIN"}}
			},
		},
		{
			name: "apparmor_profile",
			mutate: func(s map[string]any) {
				s["process"].(map[string]any)["apparmorProfile"] = "unconfined"
			},
		},
		{
			name: "selinux_label",
			mutate: func(s map[string]any) {
				s["process"].(map[string]any)["selinuxLabel"] = "system_u:system_r:spc_t:s0"
			},
		},
		{
			name: "mount_label",
			mutate: func(s map[string]any) {
				s["linux"].(map[string]any)["mountLabel"] = "context"
			},
		},
		{
			name: "mismatched_proc_ns",
			mutate: func(s map[string]any) {
				s["linux"].(map[string]any)["namespaces"] = []map[string]any{
					{"type": "mount"}, {"type": "pid"}, {"type": "ipc", "path": "/proc/1234/ns/net"},
					{"type": "uts"}, {"type": "network"}, {"type": "user"},
				}
			},
		},
		{
			name: "bind_escape",
			mutate: func(s map[string]any) {
				s["mounts"] = []map[string]any{
					{"destination": "/host", "type": "bind", "source": "/etc", "options": []string{"bind", "ro"}},
				}
			},
		},
		{
			name: "mount_uid_mappings",
			mutate: func(s map[string]any) {
				s["mounts"] = []map[string]any{
					{
						"destination": "/tmp", "type": "tmpfs", "source": "tmpfs",
						"uidMappings": []map[string]any{{"containerID": 0, "hostID": 0, "size": 1}},
					},
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, spec := minimalBundle(t)
			tc.mutate(spec)
			writeSpec(t, dir, spec)
			if _, _, err := Read(dir); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestAllowedBindSourceRKE2(t *testing.T) {
	bundle := "/run/containerd/likedocker/bundles/demo"
	for _, okPath := range []string{
		bundle + "/volumes/data",
		"/var/lib/kubelet/pods/abc/volumes/empty",
		"/run/k3s/containerd/io.containerd.grpc.v1.cri/sandboxes/123/shm",
		"/var/lib/rancher/rke2/agent/containerd/io.containerd.grpc.v1.cri/sandboxes/123/resolv.conf",
	} {
		if !allowedBindSource(okPath, bundle) {
			t.Errorf("expected allowed bind source %q", okPath)
		}
	}
	for _, badPath := range []string{
		"/etc/keepalived/keepalived.conf",
		"/run/k3s/containerd/other",
		"/var/lib/rancher/rke2/server/tls",
	} {
		if allowedBindSource(badPath, bundle) {
			t.Errorf("expected rejected bind source %q", badPath)
		}
	}
}
