package cni

import (
	"context"
	"errors"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	corev1 "k8s.io/api/core/v1"
)

// CiliumExternalAdapter enforces the Cilium protocol invariant: Cilium encodes
// a 24-bit eBPF Security Identity in VXLAN/Geneve VNI fields, so raw VXLAN
// spoofing is rejected by bpf_overlay.c. Operators should use bgp-bird (for
// Cilium BGP Control Plane in Native or Tunnel mode) or official
// CiliumExternalWorkload CRDs.
type CiliumExternalAdapter struct{}

func NewCiliumExternalAdapter() *CiliumExternalAdapter { return &CiliumExternalAdapter{} }
func (a *CiliumExternalAdapter) Name() string          { return "cilium-external" }
func (a *CiliumExternalAdapter) Init(context.Context, *guard.SafetyGuard) (LocalEndpoint, error) {
	return LocalEndpoint{}, errors.New("cilium-external: Cilium VXLAN/Geneve carries 24-bit eBPF Security Identity in VNI; use cni.driver=bgp-bird (Cilium BGP Control Plane) or cni.driver=wireguard")
}
func (a *CiliumExternalAdapter) ReconcilePeer(context.Context, *corev1.Node) (bool, error) {
	return false, nil
}
func (a *CiliumExternalAdapter) RemovePeer(context.Context, string) error { return nil }
func (a *CiliumExternalAdapter) Healthy() error                           { return nil }
func (a *CiliumExternalAdapter) Cleanup() error                           { return nil }

// KubeOVNGatewayAdapter enforces the OVN Geneve TLV invariant: OVN encodes
// logical datapath/port TLV metadata inside Geneve options. Use Kube-OVN
// Underlay Subnets, VpcNatGateway + bgp-bird, or wireguard fallback.
type KubeOVNGatewayAdapter struct{}

func NewKubeOVNGatewayAdapter() *KubeOVNGatewayAdapter { return &KubeOVNGatewayAdapter{} }
func (a *KubeOVNGatewayAdapter) Name() string          { return "kubeovn-gateway" }
func (a *KubeOVNGatewayAdapter) Init(context.Context, *guard.SafetyGuard) (LocalEndpoint, error) {
	return LocalEndpoint{}, errors.New("kubeovn-gateway: OVN Geneve carries logical port TLV metadata; use Kube-OVN Underlay Subnet/VpcNatGateway with cni.driver=bgp-bird or cni.driver=wireguard")
}
func (a *KubeOVNGatewayAdapter) ReconcilePeer(context.Context, *corev1.Node) (bool, error) {
	return false, nil
}
func (a *KubeOVNGatewayAdapter) RemovePeer(context.Context, string) error { return nil }
func (a *KubeOVNGatewayAdapter) Healthy() error                           { return nil }
func (a *KubeOVNGatewayAdapter) Cleanup() error                           { return nil }
