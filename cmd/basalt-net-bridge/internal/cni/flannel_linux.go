//go:build linux

package cni

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
)

type FlannelDriver struct {
	mode       string // "flannel-vxlan" or "flannel-hostgw"
	vnodeCfg   config.VirtualNodeConfig
	vxlanCfg   config.VXLANConfig
	guard      *guard.SafetyGuard
	returnIP   netip.Addr
	publicIP   netip.Addr
	vxlanIndex int
	vtepMAC    net.HardwareAddr

	mu    sync.Mutex
	peers map[string]NodePeer
}

func NewFlannelDriver(mode string, vnodeCfg config.VirtualNodeConfig, vxlanCfg config.VXLANConfig) *FlannelDriver {
	if vxlanCfg.Interface == "" {
		vxlanCfg.Interface = "flannel.1"
	}
	if vxlanCfg.VNI <= 0 {
		vxlanCfg.VNI = 1
	}
	if vxlanCfg.Port <= 0 {
		vxlanCfg.Port = 8472
	}
	if vxlanCfg.MTU <= 0 {
		vxlanCfg.MTU = 1450
	}
	return &FlannelDriver{
		mode:     mode,
		vnodeCfg: vnodeCfg,
		vxlanCfg: vxlanCfg,
		peers:    map[string]NodePeer{},
	}
}

func (d *FlannelDriver) Name() string { return d.mode }

func (d *FlannelDriver) Init(_ context.Context, g *guard.SafetyGuard) (LocalEndpoint, error) {
	d.guard = g
	var err error
	d.returnIP, err = netip.ParseAddr(d.vnodeCfg.ReturnIP)
	if err != nil {
		return LocalEndpoint{}, err
	}
	d.publicIP, err = netip.ParseAddr(d.vnodeCfg.PublicIP)
	if err != nil {
		return LocalEndpoint{}, err
	}
	if d.mode == "flannel-hostgw" {
		return LocalEndpoint{
			Annotations: BuildFlannelAnnotations(d.publicIP, nil, 0, "host-gw"),
		}, nil
	}
	link, err := ensureVXLANLink(d.vxlanCfg.Interface, d.vxlanCfg.VNI, d.vxlanCfg.Port, d.vxlanCfg.MTU, d.publicIP, d.returnIP)
	if err != nil {
		return LocalEndpoint{}, err
	}
	d.vxlanIndex = link.Attrs().Index
	d.vtepMAC = link.Attrs().HardwareAddr
	return LocalEndpoint{
		Interface:   d.vxlanCfg.Interface,
		VtepMAC:     d.vtepMAC,
		Annotations: BuildFlannelAnnotations(d.publicIP, d.vtepMAC, d.vxlanCfg.VNI, "vxlan"),
	}, nil
}

func (d *FlannelDriver) ReconcilePeer(_ context.Context, node *corev1.Node) (bool, error) {
	if node.Name == d.vnodeCfg.Name {
		return false, nil
	}
	peer, ok, err := ParseFlannelPeer(node)
	if err != nil || !ok {
		return false, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, cidr := range peer.PodCIDRs {
		if err := d.guard.CheckRoutePrefix(cidr); err != nil {
			return false, fmt.Errorf("peer %s: %w", peer.Name, err)
		}
		_, ipNet, err := net.ParseCIDR(cidr.String())
		if err != nil {
			return false, err
		}
		if d.mode == "flannel-hostgw" {
			route := &netlink.Route{
				Dst:      ipNet,
				Gw:       net.IP(peer.PublicIP.AsSlice()),
				Src:      net.IP(d.returnIP.AsSlice()),
				Protocol: netlink.RouteProtocol(d.guard.RouteProtocol()),
			}
			if err := netlink.RouteReplace(route); err != nil {
				return false, fmt.Errorf("flannel-hostgw route %s via %s: %w", cidr, peer.PublicIP, err)
			}
			continue
		}
		if len(peer.VtepMAC) == 0 {
			return false, nil
		}
		gwIP := net.IP(peer.TunnelIP.AsSlice())
		// 1. Permanent ARP entry: peer flannel.1 IP -> peer VtepMAC
		arp := &netlink.Neigh{
			LinkIndex:    d.vxlanIndex,
			State:        netlink.NUD_PERMANENT,
			Type:         unix.RTN_UNICAST,
			IP:           gwIP,
			HardwareAddr: peer.VtepMAC,
		}
		if err := netlink.NeighSet(arp); err != nil {
			return false, fmt.Errorf("flannel-vxlan arp %s: %w", peer.Name, err)
		}
		// 2. Bridge FDB entry: peer VtepMAC -> peer physical PublicIP
		fdb := &netlink.Neigh{
			LinkIndex:    d.vxlanIndex,
			Family:       unix.AF_BRIDGE,
			State:        netlink.NUD_PERMANENT,
			Flags:        netlink.NTF_SELF,
			IP:           net.IP(peer.PublicIP.AsSlice()),
			HardwareAddr: peer.VtepMAC,
		}
		if err := netlink.NeighSet(fdb); err != nil {
			return false, fmt.Errorf("flannel-vxlan fdb %s: %w", peer.Name, err)
		}
		// 3. On-link VXLAN route with src=returnIP for symmetric return traffic
		route := &netlink.Route{
			LinkIndex: d.vxlanIndex,
			Dst:       ipNet,
			Gw:        gwIP,
			Src:       net.IP(d.returnIP.AsSlice()),
			Flags:     int(netlink.FLAG_ONLINK),
			Protocol:  netlink.RouteProtocol(d.guard.RouteProtocol()),
		}
		if err := netlink.RouteReplace(route); err != nil {
			return false, fmt.Errorf("flannel-vxlan route %s: %w", cidr, err)
		}
	}
	d.peers[peer.Name] = peer
	return true, nil
}

func (d *FlannelDriver) RemovePeer(_ context.Context, nodeName string) error {
	d.mu.Lock()
	peer, ok := d.peers[nodeName]
	delete(d.peers, nodeName)
	d.mu.Unlock()
	if !ok {
		return nil
	}
	var errs error
	for _, cidr := range peer.PodCIDRs {
		_, ipNet, err := net.ParseCIDR(cidr.String())
		if err != nil {
			continue
		}
		route := &netlink.Route{Dst: ipNet, Protocol: netlink.RouteProtocol(d.guard.RouteProtocol())}
		if d.vxlanIndex > 0 {
			route.LinkIndex = d.vxlanIndex
		}
		if err := netlink.RouteDel(route); err != nil && !errors.Is(err, unix.ESRCH) {
			errs = errors.Join(errs, err)
		}
	}
	if d.mode == "flannel-vxlan" && d.vxlanIndex > 0 && len(peer.VtepMAC) > 0 {
		_ = netlink.NeighDel(&netlink.Neigh{LinkIndex: d.vxlanIndex, IP: net.IP(peer.TunnelIP.AsSlice())})
		_ = netlink.NeighDel(&netlink.Neigh{LinkIndex: d.vxlanIndex, Family: unix.AF_BRIDGE, Flags: netlink.NTF_SELF, IP: net.IP(peer.PublicIP.AsSlice()), HardwareAddr: peer.VtepMAC})
	}
	return errs
}

func (d *FlannelDriver) Healthy() error {
	if d.mode == "flannel-hostgw" {
		return nil
	}
	if d.vxlanIndex <= 0 {
		return errors.New("flannel VXLAN interface not initialized")
	}
	l, err := netlink.LinkByIndex(d.vxlanIndex)
	if err != nil {
		return err
	}
	if l.Attrs().Flags&net.FlagUp == 0 {
		return fmt.Errorf("interface %s is down", d.vxlanCfg.Interface)
	}
	return nil
}

func (d *FlannelDriver) Cleanup() error {
	var errs error
	errs = errors.Join(errs, guard.CleanupOwnedRoutes(d.guard.RouteProtocol()))
	if d.mode == "flannel-vxlan" && d.vxlanCfg.Interface != "" {
		if l, err := netlink.LinkByName(d.vxlanCfg.Interface); err == nil {
			errs = errors.Join(errs, netlink.LinkDel(l))
		}
	}
	return errs
}

func ensureVXLANLink(name string, vni, port, mtu int, publicIP, returnIP netip.Addr) (netlink.Link, error) {
	if old, err := netlink.LinkByName(name); err == nil {
		_ = netlink.LinkDel(old)
	}
	vxlan := &netlink.Vxlan{
		LinkAttrs: netlink.LinkAttrs{
			Name: name,
			MTU:  mtu,
		},
		VxlanId:  vni,
		SrcAddr:  net.IP(publicIP.AsSlice()),
		Port:     port,
		Learning: false,
	}
	if err := netlink.LinkAdd(vxlan); err != nil {
		return nil, fmt.Errorf("create vxlan %s: %w", name, err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		return nil, err
	}
	addr := &netlink.Addr{
		IPNet: &net.IPNet{
			IP:   net.IP(returnIP.AsSlice()),
			Mask: net.CIDRMask(32, 32),
		},
	}
	if err := netlink.AddrReplace(link, addr); err != nil {
		return nil, fmt.Errorf("assign %s to %s: %w", returnIP, name, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return nil, fmt.Errorf("bring up %s: %w", name, err)
	}
	return netlink.LinkByIndex(link.Attrs().Index)
}
