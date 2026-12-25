//go:build linux

package cni

import (
	"cmp"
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

type overlayDriver struct {
	mode               string
	vnodeCfg           config.VirtualNodeConfig
	vxlanCfg           config.VXLANConfig
	ipipCfg            config.IPIPConfig
	guard              *guard.SafetyGuard
	returnIP, publicIP netip.Addr
	linkIndex          int
	linkName           string
	mu                 sync.Mutex
	peers              map[string]NodePeer
}

type FlannelDriver = overlayDriver
type CalicoDriver = overlayDriver

func applyVXLANDefaults(v config.VXLANConfig, iface string, vni, port int) config.VXLANConfig {
	v.Interface = cmp.Or(v.Interface, iface)
	if v.VNI <= 0 {
		v.VNI = vni
	}
	if v.Port <= 0 {
		v.Port = port
	}
	if v.MTU <= 0 {
		v.MTU = 1450
	}
	return v
}

func NewFlannelDriver(mode string, vnodeCfg config.VirtualNodeConfig, vxlanCfg config.VXLANConfig) *FlannelDriver {
	return &overlayDriver{
		mode: mode, vnodeCfg: vnodeCfg,
		vxlanCfg: applyVXLANDefaults(vxlanCfg, "flannel.1", 1, 8472),
		peers:    map[string]NodePeer{},
	}
}

func NewCalicoDriver(mode string, vnodeCfg config.VirtualNodeConfig, vxlanCfg config.VXLANConfig, ipipCfg config.IPIPConfig) *CalicoDriver {
	ipipCfg.Interface = cmp.Or(ipipCfg.Interface, "tunl0")
	if ipipCfg.MTU <= 0 {
		ipipCfg.MTU = 1480
	}
	return &overlayDriver{
		mode: mode, vnodeCfg: vnodeCfg,
		vxlanCfg: applyVXLANDefaults(vxlanCfg, "vxlan.calico", 4096, 4789),
		ipipCfg:  ipipCfg,
		peers:    map[string]NodePeer{},
	}
}

func (d *overlayDriver) Name() string { return d.mode }

func (d *overlayDriver) Init(_ context.Context, g *guard.SafetyGuard) (LocalEndpoint, error) {
	d.guard = g
	var err error
	if d.returnIP, err = netip.ParseAddr(d.vnodeCfg.ReturnIP); err != nil {
		return LocalEndpoint{}, err
	}
	if d.publicIP, err = netip.ParseAddr(d.vnodeCfg.PublicIP); err != nil {
		return LocalEndpoint{}, err
	}
	switch d.mode {
	case "flannel-hostgw":
		return LocalEndpoint{Annotations: BuildFlannelAnnotations(d.publicIP, nil, 0, "host-gw")}, nil
	case "flannel-vxlan", "calico-vxlan":
		link, err := ensureVXLANLink(d.vxlanCfg.Interface, d.vxlanCfg.VNI, d.vxlanCfg.Port, d.vxlanCfg.MTU, d.publicIP, d.returnIP)
		if err != nil {
			return LocalEndpoint{}, err
		}
		d.linkIndex, d.linkName = link.Attrs().Index, d.vxlanCfg.Interface
		mac := link.Attrs().HardwareAddr
		ann := BuildCalicoAnnotations(d.publicIP, d.returnIP, mac, d.mode)
		if d.mode == "flannel-vxlan" {
			ann = BuildFlannelAnnotations(d.publicIP, mac, d.vxlanCfg.VNI, "vxlan")
		}
		return LocalEndpoint{Interface: d.linkName, VtepMAC: mac, Annotations: ann}, nil
	default: // calico-ipip
		link, err := netlink.LinkByName(d.ipipCfg.Interface)
		if err != nil {
			if addErr := netlink.LinkAdd(&netlink.Iptun{LinkAttrs: netlink.LinkAttrs{Name: d.ipipCfg.Interface, MTU: d.ipipCfg.MTU}}); addErr != nil {
				return LocalEndpoint{}, fmt.Errorf("create ipip %s: %w", d.ipipCfg.Interface, addErr)
			}
			if link, err = netlink.LinkByName(d.ipipCfg.Interface); err != nil {
				return LocalEndpoint{}, err
			}
		}
		_ = netlink.LinkSetMTU(link, d.ipipCfg.MTU)
		if err := assignHostAddrUp(link, d.returnIP); err != nil {
			return LocalEndpoint{}, err
		}
		d.linkIndex, d.linkName = link.Attrs().Index, d.ipipCfg.Interface
		return LocalEndpoint{Interface: d.linkName, Annotations: BuildCalicoAnnotations(d.publicIP, d.returnIP, nil, d.mode)}, nil
	}
}

func (d *overlayDriver) ReconcilePeer(_ context.Context, node *corev1.Node) (bool, error) {
	if node.Name == d.vnodeCfg.Name {
		return false, nil
	}
	parse := ParseCalicoPeer
	if d.mode == "flannel-vxlan" || d.mode == "flannel-hostgw" {
		parse = ParseFlannelPeer
	}
	peer, ok, err := parse(node)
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
		switch d.mode {
		case "flannel-hostgw":
			if err := netlink.RouteReplace(&netlink.Route{
				Dst: ipNet, Gw: net.IP(peer.PublicIP.AsSlice()), Src: net.IP(d.returnIP.AsSlice()),
				Protocol: netlink.RouteProtocol(d.guard.RouteProtocol()),
			}); err != nil {
				return false, fmt.Errorf("flannel-hostgw route %s via %s: %w", cidr, peer.PublicIP, err)
			}
		case "flannel-vxlan", "calico-vxlan":
			if len(peer.VtepMAC) == 0 || !peer.TunnelIP.IsValid() {
				return false, nil
			}
			if err := installVXLANPeer(d.linkIndex, ipNet, peer, d.returnIP, d.guard.RouteProtocol()); err != nil {
				return false, err
			}
		default: // calico-ipip
			if err := netlink.RouteReplace(&netlink.Route{
				LinkIndex: d.linkIndex, Dst: ipNet, Gw: net.IP(peer.PublicIP.AsSlice()),
				Src: net.IP(d.returnIP.AsSlice()), Flags: int(netlink.FLAG_ONLINK), Protocol: netlink.RouteProtocol(d.guard.RouteProtocol()),
			}); err != nil {
				return false, err
			}
		}
	}
	d.peers[peer.Name] = peer
	return true, nil
}

func (d *overlayDriver) RemovePeer(_ context.Context, nodeName string) error {
	d.mu.Lock()
	peer, ok := d.peers[nodeName]
	delete(d.peers, nodeName)
	d.mu.Unlock()
	if !ok {
		return nil
	}
	errs := removePeerRoutes(d.linkIndex, peer.PodCIDRs, d.guard.RouteProtocol())
	if d.mode == "flannel-vxlan" && d.linkIndex > 0 && len(peer.VtepMAC) > 0 {
		_ = netlink.NeighDel(&netlink.Neigh{LinkIndex: d.linkIndex, IP: net.IP(peer.TunnelIP.AsSlice())})
		_ = netlink.NeighDel(&netlink.Neigh{LinkIndex: d.linkIndex, Family: unix.AF_BRIDGE, Flags: netlink.NTF_SELF, IP: net.IP(peer.PublicIP.AsSlice()), HardwareAddr: peer.VtepMAC})
	}
	return errs
}

func (d *overlayDriver) Healthy() error {
	if d.mode == "flannel-hostgw" {
		return nil
	}
	return checkLinkUp(d.linkIndex, d.linkName)
}

func (d *overlayDriver) Cleanup() error {
	iface := ""
	if d.mode == "flannel-vxlan" || d.mode == "calico-vxlan" {
		iface = d.linkName
	}
	return cleanupTunnel(d.guard.RouteProtocol(), iface)
}

func assignHostAddrUp(link netlink.Link, ip netip.Addr) error {
	addr := &netlink.Addr{IPNet: &net.IPNet{IP: net.IP(ip.AsSlice()), Mask: net.CIDRMask(32, 32)}}
	if err := netlink.AddrReplace(link, addr); err != nil {
		return fmt.Errorf("assign %s to %s: %w", ip, link.Attrs().Name, err)
	}
	return netlink.LinkSetUp(link)
}

func ensureVXLANLink(name string, vni, port, mtu int, publicIP, returnIP netip.Addr) (netlink.Link, error) {
	if old, err := netlink.LinkByName(name); err == nil {
		_ = netlink.LinkDel(old)
	}
	if err := netlink.LinkAdd(&netlink.Vxlan{
		LinkAttrs: netlink.LinkAttrs{Name: name, MTU: mtu},
		VxlanId:   vni, SrcAddr: net.IP(publicIP.AsSlice()), Port: port, Learning: false,
	}); err != nil {
		return nil, fmt.Errorf("create vxlan %s: %w", name, err)
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		return nil, err
	}
	if err := assignHostAddrUp(link, returnIP); err != nil {
		return nil, err
	}
	return netlink.LinkByIndex(link.Attrs().Index)
}

func installVXLANPeer(linkIdx int, ipNet *net.IPNet, peer NodePeer, returnIP netip.Addr, proto int) error {
	gwIP := net.IP(peer.TunnelIP.AsSlice())
	if err := netlink.NeighSet(&netlink.Neigh{
		LinkIndex: linkIdx, State: netlink.NUD_PERMANENT, Type: unix.RTN_UNICAST, IP: gwIP, HardwareAddr: peer.VtepMAC,
	}); err != nil {
		return fmt.Errorf("vxlan arp %s: %w", peer.Name, err)
	}
	if err := netlink.NeighSet(&netlink.Neigh{
		LinkIndex: linkIdx, Family: unix.AF_BRIDGE, State: netlink.NUD_PERMANENT, Flags: netlink.NTF_SELF,
		IP: net.IP(peer.PublicIP.AsSlice()), HardwareAddr: peer.VtepMAC,
	}); err != nil {
		return fmt.Errorf("vxlan fdb %s: %w", peer.Name, err)
	}
	return netlink.RouteReplace(&netlink.Route{
		LinkIndex: linkIdx, Dst: ipNet, Gw: gwIP, Src: net.IP(returnIP.AsSlice()),
		Flags: int(netlink.FLAG_ONLINK), Protocol: netlink.RouteProtocol(proto),
	})
}

func removePeerRoutes(linkIdx int, cidrs []netip.Prefix, proto int) error {
	var errs error
	for _, cidr := range cidrs {
		if _, ipNet, err := net.ParseCIDR(cidr.String()); err == nil {
			r := &netlink.Route{Dst: ipNet, Protocol: netlink.RouteProtocol(proto)}
			if linkIdx > 0 {
				r.LinkIndex = linkIdx
			}
			if err := netlink.RouteDel(r); err != nil && !errors.Is(err, unix.ESRCH) {
				errs = errors.Join(errs, err)
			}
		}
	}
	return errs
}

func checkLinkUp(idx int, name string) error {
	if idx <= 0 {
		return fmt.Errorf("interface %s not initialized", name)
	}
	l, err := netlink.LinkByIndex(idx)
	if err != nil {
		return err
	}
	if l.Attrs().Flags&net.FlagUp == 0 {
		return fmt.Errorf("interface %s is down", name)
	}
	return nil
}

func cleanupTunnel(proto int, iface string) error {
	errs := guard.CleanupOwnedRoutes(proto)
	if iface != "" {
		if l, err := netlink.LinkByName(iface); err == nil {
			errs = errors.Join(errs, netlink.LinkDel(l))
		}
	}
	return errs
}
