//go:build linux

package cni

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	"github.com/vishvananda/netlink"
	corev1 "k8s.io/api/core/v1"
)

// WireGuardDriver provides a CNI-agnostic encrypted fallback tunnel to an
// in-cluster HA WireGuard gateway Deployment for proprietary/unsupported CNIs
// or strict cross-VPC firewall topologies.
type WireGuardDriver struct {
	vnodeCfg  config.VirtualNodeConfig
	wgCfg     config.WireGuardConfig
	guard     *guard.SafetyGuard
	linkIndex int
	returnIP  netip.Addr
}

func NewWireGuardDriver(vnodeCfg config.VirtualNodeConfig, wgCfg config.WireGuardConfig) *WireGuardDriver {
	return &WireGuardDriver{vnodeCfg: vnodeCfg, wgCfg: wgCfg}
}

func (d *WireGuardDriver) Name() string { return "wireguard" }

func (d *WireGuardDriver) Init(_ context.Context, g *guard.SafetyGuard) (LocalEndpoint, error) {
	d.guard = g
	var err error
	d.returnIP, err = netip.ParseAddr(d.vnodeCfg.ReturnIP)
	if err != nil {
		return LocalEndpoint{}, err
	}
	if old, err := netlink.LinkByName(d.wgCfg.Interface); err == nil {
		_ = netlink.LinkDel(old)
	}
	wgLink := &netlink.Wireguard{
		LinkAttrs: netlink.LinkAttrs{Name: d.wgCfg.Interface, MTU: d.wgCfg.MTU},
	}
	if err := netlink.LinkAdd(wgLink); err != nil {
		return LocalEndpoint{}, fmt.Errorf("create wireguard %s: %w", d.wgCfg.Interface, err)
	}
	link, err := netlink.LinkByName(d.wgCfg.Interface)
	if err != nil {
		return LocalEndpoint{}, err
	}
	d.linkIndex = link.Attrs().Index
	addr := &netlink.Addr{IPNet: &net.IPNet{IP: net.IP(d.returnIP.AsSlice()), Mask: net.CIDRMask(32, 32)}}
	if err := netlink.AddrReplace(link, addr); err != nil {
		return LocalEndpoint{}, err
	}
	args := []string{"set", d.wgCfg.Interface}
	if d.wgCfg.PrivateKeyFile != "" {
		args = append(args, "private-key", d.wgCfg.PrivateKeyFile)
	}
	if d.wgCfg.ListenPort > 0 {
		args = append(args, "listen-port", strconv.Itoa(d.wgCfg.ListenPort))
	}
	for _, p := range d.wgCfg.Peers {
		args = append(args, "peer", p.PublicKey, "endpoint", p.Endpoint, "allowed-ips", strings.Join(p.AllowedIPs, ","))
		if p.PersistentKeepalive > 0 {
			args = append(args, "persistent-keepalive", strconv.Itoa(p.PersistentKeepalive))
		}
	}
	if len(args) > 2 {
		if out, err := exec.Command("wg", args...).CombinedOutput(); err != nil {
			return LocalEndpoint{}, fmt.Errorf("configure wireguard: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return LocalEndpoint{}, err
	}
	for _, cidr := range append(d.guard.AllowedPodCIDRs(), d.guard.AllowedServiceCIDRs()...) {
		if err := d.guard.CheckRoutePrefix(cidr); err != nil {
			return LocalEndpoint{}, err
		}
		_, ipNet, err := net.ParseCIDR(cidr.String())
		if err != nil {
			return LocalEndpoint{}, err
		}
		if err := netlink.RouteReplace(&netlink.Route{
			LinkIndex: d.linkIndex,
			Dst:       ipNet,
			Src:       net.IP(d.returnIP.AsSlice()),
			Protocol:  netlink.RouteProtocol(d.guard.RouteProtocol()),
		}); err != nil {
			return LocalEndpoint{}, err
		}
	}
	return LocalEndpoint{Interface: d.wgCfg.Interface}, nil
}

func (d *WireGuardDriver) ReconcilePeer(context.Context, *corev1.Node) (bool, error) { return true, nil }
func (d *WireGuardDriver) RemovePeer(context.Context, string) error                  { return nil }
func (d *WireGuardDriver) Healthy() error {
	if d.linkIndex <= 0 {
		return errors.New("wireguard interface not initialized")
	}
	l, err := netlink.LinkByIndex(d.linkIndex)
	if err != nil {
		return err
	}
	if l.Attrs().Flags&net.FlagUp == 0 {
		return fmt.Errorf("wireguard interface %s is down", d.wgCfg.Interface)
	}
	return nil
}

func (d *WireGuardDriver) Cleanup() error {
	errs := guard.CleanupOwnedRoutes(d.guard.RouteProtocol())
	if l, err := netlink.LinkByName(d.wgCfg.Interface); err == nil {
		errs = errors.Join(errs, netlink.LinkDel(l))
	}
	return errs
}
