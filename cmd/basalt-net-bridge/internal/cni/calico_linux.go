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

type CalicoDriver struct {
	mode      string // "calico-vxlan" or "calico-ipip"
	vnodeCfg  config.VirtualNodeConfig
	vxlanCfg  config.VXLANConfig
	ipipCfg   config.IPIPConfig
	guard     *guard.SafetyGuard
	returnIP  netip.Addr
	publicIP  netip.Addr
	linkIndex int
	linkName  string

	mu    sync.Mutex
	peers map[string]NodePeer
}

func NewCalicoDriver(mode string, vnodeCfg config.VirtualNodeConfig, vxlanCfg config.VXLANConfig, ipipCfg config.IPIPConfig) *CalicoDriver {
	if vxlanCfg.Interface == "" {
		vxlanCfg.Interface = "vxlan.calico"
	}
	if vxlanCfg.VNI <= 0 {
		vxlanCfg.VNI = 4096
	}
	if vxlanCfg.Port <= 0 {
		vxlanCfg.Port = 4789
	}
	if vxlanCfg.MTU <= 0 {
		vxlanCfg.MTU = 1450
	}
	if ipipCfg.Interface == "" {
		ipipCfg.Interface = "tunl0"
	}
	if ipipCfg.MTU <= 0 {
		ipipCfg.MTU = 1480
	}
	return &CalicoDriver{
		mode:     mode,
		vnodeCfg: vnodeCfg,
		vxlanCfg: vxlanCfg,
		ipipCfg:  ipipCfg,
		peers:    map[string]NodePeer{},
	}
}

func (d *CalicoDriver) Name() string { return d.mode }

func (d *CalicoDriver) Init(_ context.Context, g *guard.SafetyGuard) (LocalEndpoint, error) {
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
	if d.mode == "calico-vxlan" {
		link, err := ensureVXLANLink(d.vxlanCfg.Interface, d.vxlanCfg.VNI, d.vxlanCfg.Port, d.vxlanCfg.MTU, d.publicIP, d.returnIP)
		if err != nil {
			return LocalEndpoint{}, err
		}
		d.linkIndex = link.Attrs().Index
		d.linkName = d.vxlanCfg.Interface
		return LocalEndpoint{
			Interface:   d.linkName,
			VtepMAC:     link.Attrs().HardwareAddr,
			Annotations: BuildCalicoAnnotations(d.publicIP, d.returnIP, link.Attrs().HardwareAddr, d.mode),
		}, nil
	}
	// calico-ipip: ensure tunl0 (ipip) link is up with returnIP/32 and MTU 1480.
	link, err := netlink.LinkByName(d.ipipCfg.Interface)
	if err != nil {
		iptun := &netlink.Iptun{
			LinkAttrs: netlink.LinkAttrs{Name: d.ipipCfg.Interface, MTU: d.ipipCfg.MTU},
		}
		if addErr := netlink.LinkAdd(iptun); addErr != nil {
			return LocalEndpoint{}, fmt.Errorf("create ipip %s: %w", d.ipipCfg.Interface, addErr)
		}
		link, err = netlink.LinkByName(d.ipipCfg.Interface)
		if err != nil {
			return LocalEndpoint{}, err
		}
	}
	_ = netlink.LinkSetMTU(link, d.ipipCfg.MTU)
	addr := &netlink.Addr{IPNet: &net.IPNet{IP: net.IP(d.returnIP.AsSlice()), Mask: net.CIDRMask(32, 32)}}
	if err := netlink.AddrReplace(link, addr); err != nil {
		return LocalEndpoint{}, fmt.Errorf("assign %s to %s: %w", d.returnIP, d.ipipCfg.Interface, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return LocalEndpoint{}, err
	}
	d.linkIndex = link.Attrs().Index
	d.linkName = d.ipipCfg.Interface
	return LocalEndpoint{
		Interface:   d.linkName,
		Annotations: BuildCalicoAnnotations(d.publicIP, d.returnIP, nil, d.mode),
	}, nil
}

func (d *CalicoDriver) ReconcilePeer(_ context.Context, node *corev1.Node) (bool, error) {
	if node.Name == d.vnodeCfg.Name {
		return false, nil
	}
	peer, ok, err := ParseCalicoPeer(node)
	if err != nil || !ok {
		return false, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, cidr := range peer.PodCIDRs {
		if err := d.guard.CheckRoutePrefix(cidr); err != nil {
			return false, fmt.Errorf("calico peer %s: %w", peer.Name, err)
		}
		_, ipNet, err := net.ParseCIDR(cidr.String())
		if err != nil {
			return false, err
		}
		if d.mode == "calico-vxlan" {
			if len(peer.VtepMAC) == 0 || !peer.TunnelIP.IsValid() {
				return false, nil
			}
			gwIP := net.IP(peer.TunnelIP.AsSlice())
			if err := netlink.NeighSet(&netlink.Neigh{
				LinkIndex: d.linkIndex, State: netlink.NUD_PERMANENT, Type: unix.RTN_UNICAST,
				IP: gwIP, HardwareAddr: peer.VtepMAC,
			}); err != nil {
				return false, err
			}
			if err := netlink.NeighSet(&netlink.Neigh{
				LinkIndex: d.linkIndex, Family: unix.AF_BRIDGE, State: netlink.NUD_PERMANENT, Flags: netlink.NTF_SELF,
				IP: net.IP(peer.PublicIP.AsSlice()), HardwareAddr: peer.VtepMAC,
			}); err != nil {
				return false, err
			}
			if err := netlink.RouteReplace(&netlink.Route{
				LinkIndex: d.linkIndex, Dst: ipNet, Gw: gwIP, Src: net.IP(d.returnIP.AsSlice()),
				Flags: int(netlink.FLAG_ONLINK), Protocol: netlink.RouteProtocol(d.guard.RouteProtocol()),
			}); err != nil {
				return false, err
			}
		} else {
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

func (d *CalicoDriver) RemovePeer(_ context.Context, nodeName string) error {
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
		if err := netlink.RouteDel(&netlink.Route{LinkIndex: d.linkIndex, Dst: ipNet, Protocol: netlink.RouteProtocol(d.guard.RouteProtocol())}); err != nil && !errors.Is(err, unix.ESRCH) {
			errs = errors.Join(errs, err)
		}
	}
	return errs
}

func (d *CalicoDriver) Healthy() error {
	if d.linkIndex <= 0 {
		return errors.New("calico tunnel interface not initialized")
	}
	l, err := netlink.LinkByIndex(d.linkIndex)
	if err != nil {
		return err
	}
	if l.Attrs().Flags&net.FlagUp == 0 {
		return fmt.Errorf("calico interface %s is down", d.linkName)
	}
	return nil
}

func (d *CalicoDriver) Cleanup() error {
	errs := guard.CleanupOwnedRoutes(d.guard.RouteProtocol())
	if d.mode == "calico-vxlan" && d.linkName != "" {
		if l, err := netlink.LinkByName(d.linkName); err == nil {
			errs = errors.Join(errs, netlink.LinkDel(l))
		}
	}
	return errs
}
