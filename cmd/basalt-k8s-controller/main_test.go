package main

import (
	"testing"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func ptr[T any](v T) *T { return &v }

func TestPreparePodSecurityAndDefaults(t *testing.T) {
	pod := &core.Pod{Spec: core.PodSpec{Containers: []core.Container{{Name: "app", Image: "alpine"}}}}
	if err := preparePod(pod, "basalt-container"); err != nil {
		t.Fatal(err)
	}
	if pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName != "basalt-container" || pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatalf("unexpected defaults: class=%v automount=%v", pod.Spec.RuntimeClassName, pod.Spec.AutomountServiceAccountToken)
	}
}

func TestPreparePodRejectsUnsafeSpecs(t *testing.T) {
	warmOwner := []meta.OwnerReference{{Kind: "SandboxWarmPool", Controller: ptr(true)}}
	for _, tc := range []struct {
		name string
		pod  *core.Pod
	}{
		{"unsupported_runtime_class", &core.Pod{Spec: core.PodSpec{RuntimeClassName: ptr("runc")}}},
		{"host_network", &core.Pod{Spec: core.PodSpec{HostNetwork: true}}},
		{"host_path", &core.Pod{Spec: core.PodSpec{Volumes: []core.Volume{{Name: "v", VolumeSource: core.VolumeSource{HostPath: &core.HostPathVolumeSource{Path: "/etc"}}}}}}},
		{"privileged_container", &core.Pod{Spec: core.PodSpec{Containers: []core.Container{{Name: "c", SecurityContext: &core.SecurityContext{Privileged: ptr(true)}}}}}},
		{"privileged_ephemeral_container", &core.Pod{Spec: core.PodSpec{EphemeralContainers: []core.EphemeralContainer{{EphemeralContainerCommon: core.EphemeralContainerCommon{Name: "dbg", SecurityContext: &core.SecurityContext{Privileged: ptr(true)}}}}}}},
		{"host_port", &core.Pod{Spec: core.PodSpec{Containers: []core.Container{{Name: "c", Ports: []core.ContainerPort{{ContainerPort: 80, HostPort: 8080}}}}}}},
		{"warm_pool_deprecated_sa", &core.Pod{ObjectMeta: meta.ObjectMeta{OwnerReferences: warmOwner}, Spec: core.PodSpec{DeprecatedServiceAccount: "tenant-sa"}}},
		{"warm_pool_credentials_annotation", &core.Pod{ObjectMeta: meta.ObjectMeta{OwnerReferences: warmOwner, Annotations: map[string]string{"basalt.io/credentials": `{"secret":"s"}`}}}},
		{"microvm_filesystem_pvc", &core.Pod{Spec: core.PodSpec{
			RuntimeClassName: ptr("basalt-microvm"),
			Volumes:          []core.Volume{{Name: "data", VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: "pvc"}}}},
			Containers:       []core.Container{{Name: "c", VolumeMounts: []core.VolumeMount{{Name: "data", MountPath: "/data"}}}},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := preparePod(tc.pod, "basalt-container"); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
