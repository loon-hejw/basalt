package main

import (
	"testing"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func boolPtr(b bool) *bool    { return &b }
func strPtr(s string) *string { return &s }

func TestPreparePodSecurityAndDefaults(t *testing.T) {
	pod := &core.Pod{
		Spec: core.PodSpec{
			Containers: []core.Container{{Name: "app", Image: "alpine"}},
		},
	}
	if err := preparePod(pod, "basalt-container"); err != nil {
		t.Fatal(err)
	}
	if pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName != "basalt-container" {
		t.Fatalf("unexpected RuntimeClassName: %v", pod.Spec.RuntimeClassName)
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatal("expected AutomountServiceAccountToken=false by default")
	}
}

func TestPreparePodRejectsUnsafeSpecs(t *testing.T) {
	cases := []struct {
		name string
		pod  *core.Pod
	}{
		{
			name: "unsupported_runtime_class",
			pod:  &core.Pod{Spec: core.PodSpec{RuntimeClassName: strPtr("runc")}},
		},
		{
			name: "host_network",
			pod:  &core.Pod{Spec: core.PodSpec{HostNetwork: true}},
		},
		{
			name: "host_path",
			pod: &core.Pod{Spec: core.PodSpec{
				Volumes: []core.Volume{{Name: "v", VolumeSource: core.VolumeSource{HostPath: &core.HostPathVolumeSource{Path: "/etc"}}}},
			}},
		},
		{
			name: "privileged_container",
			pod: &core.Pod{Spec: core.PodSpec{
				Containers: []core.Container{{Name: "c", SecurityContext: &core.SecurityContext{Privileged: boolPtr(true)}}},
			}},
		},
		{
			name: "privileged_ephemeral_container",
			pod: &core.Pod{Spec: core.PodSpec{
				EphemeralContainers: []core.EphemeralContainer{{EphemeralContainerCommon: core.EphemeralContainerCommon{Name: "dbg", SecurityContext: &core.SecurityContext{Privileged: boolPtr(true)}}}},
			}},
		},
		{
			name: "host_port",
			pod: &core.Pod{Spec: core.PodSpec{
				Containers: []core.Container{{Name: "c", Ports: []core.ContainerPort{{ContainerPort: 80, HostPort: 8080}}}},
			}},
		},
		{
			name: "warm_pool_deprecated_sa",
			pod: &core.Pod{
				ObjectMeta: meta.ObjectMeta{OwnerReferences: []meta.OwnerReference{{Kind: "SandboxWarmPool", Controller: boolPtr(true)}}},
				Spec:       core.PodSpec{DeprecatedServiceAccount: "tenant-sa"},
			},
		},
		{
			name: "warm_pool_credentials_annotation",
			pod: &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					OwnerReferences: []meta.OwnerReference{{Kind: "SandboxWarmPool", Controller: boolPtr(true)}},
					Annotations:     map[string]string{"basalt.io/credentials": `{"secret":"s"}`},
				},
			},
		},
		{
			name: "microvm_filesystem_pvc",
			pod: &core.Pod{Spec: core.PodSpec{
				RuntimeClassName: strPtr("basalt-microvm"),
				Volumes:          []core.Volume{{Name: "data", VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: "pvc"}}}},
				Containers:       []core.Container{{Name: "c", VolumeMounts: []core.VolumeMount{{Name: "data", MountPath: "/data"}}}},
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := preparePod(tc.pod, "basalt-container"); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
