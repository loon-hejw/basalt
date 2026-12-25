package cni

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	corev1 "k8s.io/api/core/v1"
)

type errDriver struct{ name, msg string }

func (d *errDriver) Name() string                                                    { return d.name }
func (d *errDriver) Init(context.Context, *guard.SafetyGuard) (LocalEndpoint, error) { return LocalEndpoint{}, errors.New(d.msg) }
func (d *errDriver) ReconcilePeer(context.Context, *corev1.Node) (bool, error)       { return false, nil }
func (d *errDriver) RemovePeer(context.Context, string) error                        { return nil }
func (d *errDriver) Healthy() error                                                  { return nil }
func (d *errDriver) Cleanup() error                                                  { return nil }

func NewCiliumExternalAdapter() Driver {
	return &errDriver{"cilium-external", "cilium-external: Cilium VXLAN/Geneve carries 24-bit eBPF Security Identity in VNI; use cni.driver=bgp-bird (Cilium BGP Control Plane) or cni.driver=wireguard"}
}

func NewKubeOVNGatewayAdapter() Driver {
	return &errDriver{"kubeovn-gateway", "kubeovn-gateway: OVN Geneve carries logical port TLV metadata; use Kube-OVN Underlay Subnet/VpcNatGateway with cni.driver=bgp-bird or cni.driver=wireguard"}
}

func Open(name string, cfg *config.Config) (Driver, error) {
	switch name {
	case "flannel-vxlan", "flannel-hostgw":
		return NewFlannelDriver(name, cfg.VirtualNode, cfg.CNI.VXLAN), nil
	case "calico-vxlan", "calico-ipip":
		return NewCalicoDriver(name, cfg.VirtualNode, cfg.CNI.VXLAN, cfg.CNI.IPIP), nil
	case "bgp-bird":
		return NewBGPBirdDriver(cfg.VirtualNode, cfg.CNI.BGP), nil
	case "wireguard":
		return NewWireGuardDriver(cfg.VirtualNode, cfg.CNI.WireGuard), nil
	case "cilium-external":
		return NewCiliumExternalAdapter(), nil
	case "kubeovn-gateway":
		return NewKubeOVNGatewayAdapter(), nil
	default:
		return nil, fmt.Errorf("unsupported CNI driver %q", name)
	}
}

type NodePeer struct {
	Name, BackendType  string
	PublicIP, TunnelIP netip.Addr
	PodCIDRs           []netip.Prefix
	VtepMAC            net.HardwareAddr
	Annotations        map[string]string
}

type LocalEndpoint struct {
	Interface   string
	VtepMAC     net.HardwareAddr
	Annotations map[string]string
}

type Driver interface {
	Name() string
	Init(ctx context.Context, g *guard.SafetyGuard) (LocalEndpoint, error)
	ReconcilePeer(ctx context.Context, node *corev1.Node) (bool, error)
	RemovePeer(ctx context.Context, nodeName string) error
	Healthy() error
	Cleanup() error
}

func DetectDriver(nodes []corev1.Node) string {
	for i := range nodes {
		ann := nodes[i].Annotations
		switch {
		case ann["flannel.alpha.coreos.com/backend-type"] == "host-gw":
			return "flannel-hostgw"
		case ann["flannel.alpha.coreos.com/backend-type"] != "":
			return "flannel-vxlan"
		case ann["projectcalico.org/IPv4VXLANTunnelAddr"] != "":
			return "calico-vxlan"
		case ann["projectcalico.org/IPv4IPIPTunnelAddr"] != "":
			return "calico-ipip"
		case ann["network.cilium.io/ipv4-cilium-host"] != "", ann["io.cilium.network.ipv4-cilium-host"] != "":
			return "bgp-bird"
		case ann["ovn.kubernetes.io/ip_address"] != "", ann["ovn.kubernetes.io/logical_router"] != "":
			return "kubeovn-gateway"
		}
	}
	return "flannel-vxlan"
}

func nodeInternalIP(n *corev1.Node) (netip.Addr, bool) {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			if ip, err := netip.ParseAddr(a.Address); err == nil && ip.Is4() {
				return ip, true
			}
		}
	}
	return netip.Addr{}, false
}

func resolvePublicIP(n *corev1.Node, raw, label string) (netip.Addr, bool, error) {
	if raw != "" {
		ipPart, _, _ := strings.Cut(raw, "/")
		ip, err := netip.ParseAddr(ipPart)
		if err != nil || !ip.Is4() {
			return netip.Addr{}, false, fmt.Errorf("node %s invalid %s %q", n.Name, label, raw)
		}
		return ip, true, nil
	}
	ip, ok := nodeInternalIP(n)
	return ip, ok, nil
}

func nodePodCIDRs(n *corev1.Node) []netip.Prefix {
	raw := n.Spec.PodCIDRs
	if len(raw) == 0 && n.Spec.PodCIDR != "" {
		raw = []string{n.Spec.PodCIDR}
	}
	var out []netip.Prefix
	for _, s := range raw {
		if p, err := netip.ParsePrefix(s); err == nil && p.Addr().Is4() {
			out = append(out, p.Masked())
		}
	}
	return out
}
