package cni

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDetectDriver(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		ann        map[string]string
	}{
		{"flannel_vxlan", "flannel-vxlan", map[string]string{"flannel.alpha.coreos.com/backend-type": "vxlan"}},
		{"flannel_hostgw", "flannel-hostgw", map[string]string{"flannel.alpha.coreos.com/backend-type": "host-gw"}},
		{"calico_vxlan", "calico-vxlan", map[string]string{"projectcalico.org/IPv4VXLANTunnelAddr": "10.42.1.1"}},
		{"calico_ipip", "calico-ipip", map[string]string{"projectcalico.org/IPv4IPIPTunnelAddr": "10.42.1.1"}},
		{"cilium", "bgp-bird", map[string]string{"network.cilium.io/ipv4-cilium-host": "10.42.1.1"}},
		{"kubeovn", "kubeovn-gateway", map[string]string{"ovn.kubernetes.io/ip_address": "10.42.1.1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectDriver([]corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "n1", Annotations: tc.ann}}}); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseFlannelPeerAndAnnotations(t *testing.T) {
	mac, _ := net.ParseMAC("aa:bb:cc:dd:ee:01")
	ann := BuildFlannelAnnotations(netip.MustParseAddr("10.216.20.21"), mac, 1, "vxlan")
	peer, ok, err := ParseFlannelPeer(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-1", Annotations: ann},
		Spec:       corev1.NodeSpec{PodCIDR: "10.42.1.0/24"},
	})
	if err != nil || !ok || peer.PublicIP.String() != "10.216.20.21" || peer.TunnelIP.String() != "10.42.1.0" || peer.VtepMAC.String() != "aa:bb:cc:dd:ee:01" {
		t.Fatalf("unexpected flannel peer: %+v ok=%v err=%v", peer, ok, err)
	}
}

func TestParseCalicoPeerVXLANAndIPIP(t *testing.T) {
	mac, _ := net.ParseMAC("66:77:88:99:aa:bb")
	ann := BuildCalicoAnnotations(netip.MustParseAddr("10.216.20.22"), netip.MustParseAddr("10.42.2.1"), mac, "calico-vxlan")
	if peer, ok, err := ParseCalicoPeer(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w2", Annotations: ann}, Spec: corev1.NodeSpec{PodCIDR: "10.42.2.0/24"}}); err != nil || !ok || peer.BackendType != "vxlan" || peer.TunnelIP.String() != "10.42.2.1" {
		t.Fatalf("unexpected calico vxlan peer: %+v ok=%v err=%v", peer, ok, err)
	}
	annIPIP := BuildCalicoAnnotations(netip.MustParseAddr("10.216.20.23"), netip.MustParseAddr("10.42.3.1"), nil, "calico-ipip")
	if peer, ok, err := ParseCalicoPeer(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w3", Annotations: annIPIP}, Spec: corev1.NodeSpec{PodCIDR: "10.42.3.0/24"}}); err != nil || !ok || peer.BackendType != "ipip" || peer.PublicIP.String() != "10.216.20.23" {
		t.Fatalf("unexpected calico ipip peer: %+v ok=%v err=%v", peer, ok, err)
	}
}

func TestBGPBirdDriverRendersStrictPrefixFilter(t *testing.T) {
	confPath := filepath.Join(t.TempDir(), "bird.conf")
	g, err := guard.New(config.ScopeConfig{AllowedPodCIDRs: []string{"10.42.0.0/16"}, AllowedServiceCIDRs: []string{"10.44.0.0/24"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := NewBGPBirdDriver(
		config.VirtualNodeConfig{Name: "lb-1", PublicIP: "10.240.0.11"},
		config.BGPConfig{LocalASN: 65000, ClusterASN: 65001, HoldTime: 9, KeepaliveTime: 3, BirdConfigPath: confPath},
	)
	reloads := 0
	d.reloadFn = func(string) error { reloads++; return nil }
	if _, err := d.Init(context.Background(), g); err != nil {
		t.Fatal(err)
	}
	w1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-1"},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.240.0.2"}}},
	}
	if ok, err := d.ReconcilePeer(context.Background(), w1); err != nil || !ok {
		t.Fatalf("ReconcilePeer failed: ok=%v err=%v", ok, err)
	}
	raw, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"merge paths on;", "10.42.0.0/16+", "10.44.0.0/24+", "neighbor 10.240.0.2 as 65001;", "reject;"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("bird.conf missing %q:\n%s", want, raw)
		}
	}
	if reloads != 1 {
		t.Fatalf("expected 1 reload, got %d", reloads)
	}
}
