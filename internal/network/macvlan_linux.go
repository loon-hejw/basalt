package network

import (
	"fmt"
	"net"

	"github.com/vishvananda/netlink"
)

// macvlanName returns a temporary host-side macvlan interface name before it is
// moved into the container's network namespace and renamed to eth0.
func macvlanName(id string) string {
	short := id
	if len(short) > 8 {
		short = short[:8]
	}
	return "lkm" + short
}

// SetupContainerMacvlan creates a macvlan (bridge mode) interface on cfg.Parent,
// moves it into the container's netns, renames it to eth0, assigns cfg.CIDR,
// brings up eth0 and loopback, and installs an optional default gateway.
func SetupContainerMacvlan(id string, pid int, cfg *MacvlanConfig) error {
	parent, err := netlink.LinkByName(cfg.Parent)
	if err != nil {
		return fmt.Errorf("look up macvlan parent %s: %w", cfg.Parent, err)
	}
	tmpName := macvlanName(id)
	la := netlink.NewLinkAttrs()
	la.Name = tmpName
	la.ParentIndex = parent.Attrs().Index
	mv := &netlink.Macvlan{
		LinkAttrs: la,
		Mode:      netlink.MACVLAN_MODE_BRIDGE,
	}
	if err := netlink.LinkAdd(mv); err != nil {
		return fmt.Errorf("create macvlan %s on %s: %w", tmpName, cfg.Parent, err)
	}
	link, err := netlink.LinkByName(tmpName)
	if err != nil {
		return fmt.Errorf("look up macvlan %s: %w", tmpName, err)
	}
	if err := netlink.LinkSetNsPid(link, pid); err != nil {
		_ = netlink.LinkDel(link)
		return fmt.Errorf("move macvlan into container netns: %w", err)
	}
	return configureContainerMacvlanNetns(pid, tmpName, cfg)
}

func configureContainerMacvlanNetns(pid int, tmpName string, cfg *MacvlanConfig) error {
	h, err := handleAt(pid)
	if err != nil {
		return err
	}
	defer h.Close()

	link, err := h.LinkByName(tmpName)
	if err != nil {
		return fmt.Errorf("find macvlan %s in netns: %w", tmpName, err)
	}
	if err := h.LinkSetName(link, "eth0"); err != nil {
		return fmt.Errorf("rename macvlan to eth0: %w", err)
	}
	link, err = h.LinkByName("eth0")
	if err != nil {
		return fmt.Errorf("re-find eth0: %w", err)
	}
	addr, err := netlink.ParseAddr(cfg.CIDR)
	if err != nil {
		return fmt.Errorf("parse macvlan CIDR %s: %w", cfg.CIDR, err)
	}
	if err := h.AddrAdd(link, addr); err != nil {
		return fmt.Errorf("assign macvlan ip %s: %w", cfg.CIDR, err)
	}
	if err := h.LinkSetUp(link); err != nil {
		return fmt.Errorf("bring eth0 up: %w", err)
	}
	if lo, err := h.LinkByName("lo"); err == nil {
		_ = h.LinkSetUp(lo)
	}
	if cfg.Gateway != "" {
		route := &netlink.Route{
			LinkIndex: link.Attrs().Index,
			Gw:        net.ParseIP(cfg.Gateway),
		}
		if err := h.RouteAdd(route); err != nil {
			return fmt.Errorf("add macvlan default route via %s: %w", cfg.Gateway, err)
		}
	}
	return nil
}
