package network

import (
	"errors"
	"fmt"
	"net"
	"os"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

func shortIfaceName(prefix, id string) string {
	if len(id) > 8 {
		id = id[:8]
	}
	return prefix + id
}

func EnsureBridge() error {
	br, err := netlink.LinkByName(bridgeName)
	if err != nil {
		la := netlink.NewLinkAttrs()
		la.Name = bridgeName
		if err := netlink.LinkAdd(&netlink.Bridge{LinkAttrs: la}); err != nil {
			return fmt.Errorf("create bridge %s: %w", bridgeName, err)
		}
		if br, err = netlink.LinkByName(bridgeName); err != nil {
			return fmt.Errorf("look up new bridge: %w", err)
		}
	}
	addr, err := netlink.ParseAddr(gatewayIP + "/16")
	if err != nil {
		return fmt.Errorf("parse gateway addr: %w", err)
	}
	if err := netlink.AddrReplace(br, addr); err != nil {
		return fmt.Errorf("set bridge address: %w", err)
	}
	if err := netlink.LinkSetUp(br); err != nil {
		return fmt.Errorf("bring bridge up: %w", err)
	}
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0644); err != nil {
		return fmt.Errorf("enable ip_forward: %w", err)
	}
	return nil
}

func SetupContainerMacvlan(id string, pid int, cfg *MacvlanConfig) error {
	parent, err := netlink.LinkByName(cfg.Parent)
	if err != nil {
		return fmt.Errorf("look up macvlan parent %s: %w", cfg.Parent, err)
	}
	tmpName := shortIfaceName("lkm", id)
	la := netlink.NewLinkAttrs()
	la.Name, la.ParentIndex = tmpName, parent.Attrs().Index
	if err := netlink.LinkAdd(&netlink.Macvlan{LinkAttrs: la, Mode: netlink.MACVLAN_MODE_BRIDGE}); err != nil {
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
	return configureContainerEth0(pid, tmpName, cfg.CIDR, cfg.Gateway)
}

func SetupContainerVeth(id string, pid int, containerIP string) (string, error) {
	hostName, ctrName := shortIfaceName("lkh", id), shortIfaceName("lkc", id)
	la := netlink.NewLinkAttrs()
	la.Name = hostName
	if err := netlink.LinkAdd(&netlink.Veth{LinkAttrs: la, PeerName: ctrName}); err != nil {
		return "", fmt.Errorf("create veth pair: %w", err)
	}
	br, err := netlink.LinkByName(bridgeName)
	if err != nil {
		return hostName, fmt.Errorf("look up bridge: %w", err)
	}
	hostLink, err := netlink.LinkByName(hostName)
	if err != nil {
		return hostName, fmt.Errorf("look up host veth: %w", err)
	}
	if err := netlink.LinkSetMaster(hostLink, br); err != nil {
		return hostName, fmt.Errorf("attach veth to bridge: %w", err)
	}
	if err := netlink.LinkSetUp(hostLink); err != nil {
		return hostName, fmt.Errorf("bring host veth up: %w", err)
	}
	ctrLink, err := netlink.LinkByName(ctrName)
	if err != nil {
		return hostName, fmt.Errorf("look up container veth: %w", err)
	}
	if err := netlink.LinkSetNsPid(ctrLink, pid); err != nil {
		return hostName, fmt.Errorf("move veth into container netns: %w", err)
	}
	return hostName, configureContainerEth0(pid, ctrName, containerIP+"/16", gatewayIP)
}

func configureContainerEth0(pid int, tmpName, cidr, gateway string) error {
	h, err := handleAt(pid)
	if err != nil {
		return err
	}
	defer h.Close()
	link, err := h.LinkByName(tmpName)
	if err != nil {
		return fmt.Errorf("find %s in netns: %w", tmpName, err)
	}
	if err := h.LinkSetName(link, "eth0"); err != nil {
		return fmt.Errorf("rename %s to eth0: %w", tmpName, err)
	}
	if link, err = h.LinkByName("eth0"); err != nil {
		return fmt.Errorf("re-find eth0: %w", err)
	}
	addr, err := netlink.ParseAddr(cidr)
	if err != nil {
		return fmt.Errorf("parse addr %s: %w", cidr, err)
	}
	if err := h.AddrAdd(link, addr); err != nil {
		return fmt.Errorf("assign ip %s: %w", cidr, err)
	}
	if err := h.LinkSetUp(link); err != nil {
		return fmt.Errorf("bring eth0 up: %w", err)
	}
	if lo, err := h.LinkByName("lo"); err == nil {
		_ = h.LinkSetUp(lo)
	}
	if gateway != "" {
		if err := h.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP(gateway)}); err != nil {
			return fmt.Errorf("add default route via %s: %w", gateway, err)
		}
	}
	return nil
}

func BringUpLoopback(pid int) error {
	h, err := handleAt(pid)
	if err != nil {
		return err
	}
	defer h.Close()
	lo, err := h.LinkByName("lo")
	if err != nil {
		return fmt.Errorf("find lo in netns: %w", err)
	}
	if err := h.LinkSetUp(lo); err != nil {
		return fmt.Errorf("bring lo up: %w", err)
	}
	return nil
}

func TeardownVeth(hostName string) error {
	link, err := netlink.LinkByName(hostName)
	if err != nil {
		var missing netlink.LinkNotFoundError
		if errors.As(err, &missing) {
			return nil
		}
		return fmt.Errorf("look up veth %s: %w", hostName, err)
	}
	if err := netlink.LinkDel(link); err != nil && !errors.Is(err, unix.ENODEV) {
		return fmt.Errorf("delete veth %s: %w", hostName, err)
	}
	return nil
}

func handleAt(pid int) (*netlink.Handle, error) {
	nsHandle, err := netns.GetFromPid(pid)
	if err != nil {
		return nil, fmt.Errorf("get container netns: %w", err)
	}
	defer nsHandle.Close()
	h, err := netlink.NewHandleAt(nsHandle)
	if err != nil {
		return nil, fmt.Errorf("netlink handle in container netns: %w", err)
	}
	return h, nil
}
