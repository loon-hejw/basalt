package cni

import (
	"net"
	"net/netip"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestParseCalicoPeerVXLANAndIPIP(t *testing.T) {
	mac, _ := net.ParseMAC("66:77:88:99:aa:bb")
	ann := BuildCalicoAnnotations(netip.MustParseAddr("10.216.20.22"), netip.MustParseAddr("10.42.2.1"), mac, "calico-vxlan")
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "w2", Annotations: ann},
		Spec:       corev1.NodeSpec{PodCIDR: "10.42.2.0/24"},
	}
	peer, ok, err := ParseCalicoPeer(n)
	if err != nil || !ok || peer.BackendType != "vxlan" || peer.TunnelIP.String() != "10.42.2.1" {
		t.Fatalf("unexpected calico vxlan peer: %+v ok=%v err=%v", peer, ok, err)
	}

	annIPIP := BuildCalicoAnnotations(netip.MustParseAddr("10.216.20.23"), netip.MustParseAddr("10.42.3.1"), nil, "calico-ipip")
	n2 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "w3", Annotations: annIPIP},
		Spec:       corev1.NodeSpec{PodCIDR: "10.42.3.0/24"},
	}
	peer2, ok, err := ParseCalicoPeer(n2)
	if err != nil || !ok || peer2.BackendType != "ipip" || peer2.PublicIP.String() != "10.216.20.23" {
		t.Fatalf("unexpected calico ipip peer: %+v ok=%v err=%v", peer2, ok, err)
	}
}
