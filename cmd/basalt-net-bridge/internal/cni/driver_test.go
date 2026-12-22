package cni

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDetectDriver(t *testing.T) {
	cases := []struct {
		name string
		ann  map[string]string
		want string
	}{
		{"flannel_vxlan", map[string]string{"flannel.alpha.coreos.com/backend-type": "vxlan"}, "flannel-vxlan"},
		{"flannel_hostgw", map[string]string{"flannel.alpha.coreos.com/backend-type": "host-gw"}, "flannel-hostgw"},
		{"calico_vxlan", map[string]string{"projectcalico.org/IPv4VXLANTunnelAddr": "10.42.1.1"}, "calico-vxlan"},
		{"calico_ipip", map[string]string{"projectcalico.org/IPv4IPIPTunnelAddr": "10.42.1.1"}, "calico-ipip"},
		{"cilium", map[string]string{"network.cilium.io/ipv4-cilium-host": "10.42.1.1"}, "bgp-bird"},
		{"kubeovn", map[string]string{"ovn.kubernetes.io/ip_address": "10.42.1.1"}, "kubeovn-gateway"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DetectDriver([]corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "n1", Annotations: tc.ann}}})
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
