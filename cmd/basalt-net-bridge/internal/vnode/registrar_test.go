package vnode

import (
	"context"
	"testing"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestRegistrarLifecycle(t *testing.T) {
	cl := fake.NewSimpleClientset()
	reg := NewRegistrar(cl, config.VirtualNodeConfig{
		Name:         "basalt-vnode-lb-1",
		PublicIP:     "10.216.8.11",
		ReturnCIDR:   "10.42.254.0/25",
		ReturnIP:     "10.42.254.1",
		RegisterNode: true,
	})
	ann := map[string]string{
		"flannel.alpha.coreos.com/public-ip":    "10.216.8.11",
		"flannel.alpha.coreos.com/backend-type": "vxlan",
	}
	if err := reg.Ensure(context.Background(), ann); err != nil {
		t.Fatalf("first Ensure failed: %v", err)
	}
	node, err := cl.CoreV1().Nodes().Get(context.Background(), "basalt-vnode-lb-1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !node.Spec.Unschedulable || node.Spec.PodCIDR != "10.42.254.0/25" {
		t.Fatalf("unexpected virtual node spec: %+v", node.Spec)
	}
	if node.Labels[RoleLabelKey] != RoleLabelVal || node.Labels[ExcludeLBLabelKey] != "true" {
		t.Fatalf("missing virtual node labels: %+v", node.Labels)
	}
	if len(node.Status.Addresses) == 0 || node.Status.Addresses[0].Address != "10.216.8.11" {
		t.Fatalf("missing InternalIP status address: %+v", node.Status.Addresses)
	}
	// Idempotent update.
	if err := reg.Ensure(context.Background(), ann); err != nil {
		t.Fatalf("second Ensure failed: %v", err)
	}
	if err := reg.Cleanup(context.Background()); err != nil {
		t.Fatalf("Cleanup failed: %v", err)
	}
	if _, err := cl.CoreV1().Nodes().Get(context.Background(), "basalt-vnode-lb-1", metav1.GetOptions{}); err == nil {
		t.Fatal("virtual node still exists after cleanup")
	}
}
