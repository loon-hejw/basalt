package cni

import (
	"fmt"
	"net"
	"net/netip"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	calicoAnnIPv4Addr       = "projectcalico.org/IPv4Address"
	calicoAnnVXLANTunnelIP  = "projectcalico.org/IPv4VXLANTunnelAddr"
	calicoAnnVXLANTunnelMAC = "projectcalico.org/VXLANTunnelMACAddr"
	calicoAnnIPIPTunnelIP   = "projectcalico.org/IPv4IPIPTunnelAddr"
)

func ParseCalicoPeer(node *corev1.Node) (NodePeer, bool, error) {
	ann := node.Annotations
	if ann == nil {
		return NodePeer{}, false, nil
	}
	cidrs := nodePodCIDRs(node)
	if len(cidrs) == 0 {
		return NodePeer{}, false, nil
	}
	var pubIP netip.Addr
	if raw := ann[calicoAnnIPv4Addr]; raw != "" {
		ipPart, _, _ := strings.Cut(raw, "/")
		var err error
		pubIP, err = netip.ParseAddr(ipPart)
		if err != nil || !pubIP.Is4() {
			return NodePeer{}, false, fmt.Errorf("node %s invalid calico IPv4Address %q", node.Name, raw)
		}
	} else if ip, ok := nodeInternalIP(node); ok {
		pubIP = ip
	} else {
		return NodePeer{}, false, nil
	}

	peer := NodePeer{
		Name:        node.Name,
		PublicIP:    pubIP,
		PodCIDRs:    cidrs,
		Annotations: ann,
	}
	if vxlanIP := ann[calicoAnnVXLANTunnelIP]; vxlanIP != "" {
		ip, err := netip.ParseAddr(vxlanIP)
		if err != nil || !ip.Is4() {
			return NodePeer{}, false, fmt.Errorf("node %s invalid calico VXLAN tunnel addr %q", node.Name, vxlanIP)
		}
		peer.TunnelIP = ip
		peer.BackendType = "vxlan"
		if macStr := ann[calicoAnnVXLANTunnelMAC]; macStr != "" {
			mac, err := net.ParseMAC(macStr)
			if err != nil {
				return NodePeer{}, false, fmt.Errorf("node %s invalid calico VXLAN MAC %q", node.Name, macStr)
			}
			peer.VtepMAC = mac
		}
		return peer, true, nil
	}
	if ipipIP := ann[calicoAnnIPIPTunnelIP]; ipipIP != "" {
		ip, err := netip.ParseAddr(ipipIP)
		if err != nil || !ip.Is4() {
			return NodePeer{}, false, fmt.Errorf("node %s invalid calico IPIP tunnel addr %q", node.Name, ipipIP)
		}
		peer.TunnelIP = ip
		peer.BackendType = "ipip"
		return peer, true, nil
	}
	return NodePeer{}, false, nil
}

func BuildCalicoAnnotations(publicIP, returnIP netip.Addr, mac net.HardwareAddr, mode string) map[string]string {
	ann := map[string]string{
		calicoAnnIPv4Addr: publicIP.String() + "/32",
	}
	if mode == "calico-vxlan" {
		ann[calicoAnnVXLANTunnelIP] = returnIP.String()
		if len(mac) > 0 {
			ann[calicoAnnVXLANTunnelMAC] = mac.String()
		}
	} else {
		ann[calicoAnnIPIPTunnelIP] = returnIP.String()
	}
	return ann
}
