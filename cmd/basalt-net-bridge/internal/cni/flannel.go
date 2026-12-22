package cni

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"

	corev1 "k8s.io/api/core/v1"
)

const (
	flannelAnnPublicIP    = "flannel.alpha.coreos.com/public-ip"
	flannelAnnBackendType = "flannel.alpha.coreos.com/backend-type"
	flannelAnnBackendData = "flannel.alpha.coreos.com/backend-data"
	flannelAnnKubeSubMgr  = "flannel.alpha.coreos.com/kube-subnet-manager"
)

type flannelVXLANData struct {
	VNI     int    `json:"VNI"`
	VtepMAC string `json:"VtepMAC"`
}

// ParseFlannelPeer extracts VXLAN/Host-GW peer metadata from a K8s Node.
func ParseFlannelPeer(node *corev1.Node) (NodePeer, bool, error) {
	ann := node.Annotations
	if ann == nil {
		return NodePeer{}, false, nil
	}
	backendType := ann[flannelAnnBackendType]
	if backendType == "" {
		return NodePeer{}, false, nil
	}
	cidrs := nodePodCIDRs(node)
	if len(cidrs) == 0 {
		return NodePeer{}, false, nil
	}
	pubStr := ann[flannelAnnPublicIP]
	var pubIP netip.Addr
	if pubStr != "" {
		var err error
		pubIP, err = netip.ParseAddr(pubStr)
		if err != nil || !pubIP.Is4() {
			return NodePeer{}, false, fmt.Errorf("node %s invalid flannel public-ip %q", node.Name, pubStr)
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
		TunnelIP:    cidrs[0].Masked().Addr(), // Flannel assigns network .0 address to flannel.1
		BackendType: backendType,
		Annotations: ann,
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
		mac, err := net.ParseMAC(data.VtepMAC)
		if err != nil {
			return NodePeer{}, false, fmt.Errorf("node %s invalid flannel VtepMAC %q: %w", node.Name, data.VtepMAC, err)
		}
		peer.VtepMAC = mac
	}
	return peer, true, nil
}

// BuildFlannelAnnotations produces the exact Node annotations watched by
// flanneld (--kube-subnet-mgr) on real cluster nodes so they install return
// VXLAN/Host-GW routes back to this virtual node.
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
