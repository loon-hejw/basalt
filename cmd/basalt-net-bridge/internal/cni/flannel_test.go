package cni

import (
	"net"
	"net/netip"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestParseFlannelPeerAndAnnotations(t *testing.T) {
	mac, _ := net.ParseMAC("aa:bb:cc:dd:ee:01")
	ann := BuildFlannelAnnotations(netip.MustParseAddr("10.216.20.21"), mac, 1, "vxlan")
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "worker-1",
			Annotations: ann,
		},
		Spec: corev1.NodeSpec{PodCIDR: "10.42.1.0/24"},
	}
	peer, ok, err := ParseFlannelPeer(node)
	if err != nil || !ok {
		t.Fatalf("ParseFlannelPeer failed: ok=%v err=%v", ok, err)
	}
	if peer.PublicIP.String() != "10.216.20.21" || peer.TunnelIP.String() != "10.42.1.0" || peer.VtepMAC.String() != "aa:bb:cc:dd:ee:01" {
		t.Fatalf("unexpected peer: %+v", peer)
	}
}
