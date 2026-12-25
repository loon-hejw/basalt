package cni

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"

	corev1 "k8s.io/api/core/v1"
)

const (
	flannelAnnPublicIP      = "flannel.alpha.coreos.com/public-ip"
	flannelAnnBackendType   = "flannel.alpha.coreos.com/backend-type"
	flannelAnnBackendData   = "flannel.alpha.coreos.com/backend-data"
	flannelAnnKubeSubMgr    = "flannel.alpha.coreos.com/kube-subnet-manager"
	calicoAnnIPv4Addr       = "projectcalico.org/IPv4Address"
	calicoAnnVXLANTunnelIP  = "projectcalico.org/IPv4VXLANTunnelAddr"
	calicoAnnVXLANTunnelMAC = "projectcalico.org/VXLANTunnelMACAddr"
	calicoAnnIPIPTunnelIP   = "projectcalico.org/IPv4IPIPTunnelAddr"
)

type flannelVXLANData struct {
	VNI     int    `json:"VNI"`
	VtepMAC string `json:"VtepMAC"`
}

func ParseFlannelPeer(node *corev1.Node) (NodePeer, bool, error) {
	ann := node.Annotations
	backendType := ann[flannelAnnBackendType]
	cidrs := nodePodCIDRs(node)
	if backendType == "" || len(cidrs) == 0 {
		return NodePeer{}, false, nil
	}
	pubIP, ok, err := resolvePublicIP(node, ann[flannelAnnPublicIP], "flannel public-ip")
	if err != nil || !ok {
		return NodePeer{}, false, err
	}
	peer := NodePeer{
		Name: node.Name, PublicIP: pubIP, PodCIDRs: cidrs,
		TunnelIP: cidrs[0].Masked().Addr(), BackendType: backendType, Annotations: ann,
	}
	if backendType == "vxlan" {
		rawData := ann[flannelAnnBackendData]
		if rawData == "" {
			return NodePeer{}, false, nil
		}
		var data flannelVXLANData
		if err := json.Unmarshal([]byte(rawData), &data); err != nil {
			return NodePeer{}, false, fmt.Errorf("node %s invalid flannel backend-data: %w", node.Name, err)
		}
		if peer.VtepMAC, err = net.ParseMAC(data.VtepMAC); err != nil {
			return NodePeer{}, false, fmt.Errorf("node %s invalid flannel VtepMAC %q: %w", node.Name, data.VtepMAC, err)
		}
	}
	return peer, true, nil
}

func BuildFlannelAnnotations(publicIP netip.Addr, vtepMAC net.HardwareAddr, vni int, backendType string) map[string]string {
	ann := map[string]string{
		flannelAnnPublicIP:    publicIP.String(),
		flannelAnnBackendType: backendType,
		flannelAnnKubeSubMgr:  "true",
	}
	if backendType == "vxlan" {
		if vni <= 0 {
			vni = 1
		}
		data, _ := json.Marshal(flannelVXLANData{VNI: vni, VtepMAC: vtepMAC.String()})
		ann[flannelAnnBackendData] = string(data)
	}
	return ann
}

func ParseCalicoPeer(node *corev1.Node) (NodePeer, bool, error) {
	ann := node.Annotations
	cidrs := nodePodCIDRs(node)
	if ann == nil || len(cidrs) == 0 {
		return NodePeer{}, false, nil
	}
	pubIP, ok, err := resolvePublicIP(node, ann[calicoAnnIPv4Addr], "calico IPv4Address")
	if err != nil || !ok {
		return NodePeer{}, false, err
	}
	peer := NodePeer{Name: node.Name, PublicIP: pubIP, PodCIDRs: cidrs, Annotations: ann}
	for _, spec := range []struct{ key, backend, label string }{
		{calicoAnnVXLANTunnelIP, "vxlan", "calico VXLAN tunnel addr"},
		{calicoAnnIPIPTunnelIP, "ipip", "calico IPIP tunnel addr"},
	} {
		raw := ann[spec.key]
		if raw == "" {
			continue
		}
		ip, err := netip.ParseAddr(raw)
		if err != nil || !ip.Is4() {
			return NodePeer{}, false, fmt.Errorf("node %s invalid %s %q", node.Name, spec.label, raw)
		}
		peer.TunnelIP, peer.BackendType = ip, spec.backend
		if spec.backend == "vxlan" && ann[calicoAnnVXLANTunnelMAC] != "" {
			if peer.VtepMAC, err = net.ParseMAC(ann[calicoAnnVXLANTunnelMAC]); err != nil {
				return NodePeer{}, false, fmt.Errorf("node %s invalid calico VXLAN MAC %q: %w", node.Name, ann[calicoAnnVXLANTunnelMAC], err)
			}
		}
		return peer, true, nil
	}
	return NodePeer{}, false, nil
}

func BuildCalicoAnnotations(publicIP, returnIP netip.Addr, mac net.HardwareAddr, mode string) map[string]string {
	ann := map[string]string{calicoAnnIPv4Addr: publicIP.String() + "/32"}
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
