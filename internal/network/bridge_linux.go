package network

import (
	"fmt"
	"os"

	"github.com/vishvananda/netlink"
)

// EnsureBridge makes sure the basalt0 bridge exists with the gateway IP,
// is up, and that IP forwarding is enabled. It is idempotent — safe to call on
// every container start.
func EnsureBridge() error {
	br, err := ensureBridgeLink()
	if err != nil {
		return err
	}

	// Assign the gateway address if not already present.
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

	if err := enableIPForward(); err != nil {
		return err
	}
	return nil
}

// ensureBridgeLink returns the bridge link, creating it if it does not exist.
func ensureBridgeLink() (netlink.Link, error) {
	if link, err := netlink.LinkByName(bridgeName); err == nil {
		return link, nil
	}
	la := netlink.NewLinkAttrs()
	la.Name = bridgeName
	br := &netlink.Bridge{LinkAttrs: la}
	if err := netlink.LinkAdd(br); err != nil {
		return nil, fmt.Errorf("create bridge %s: %w", bridgeName, err)
	}
	link, err := netlink.LinkByName(bridgeName)
	if err != nil {
		return nil, fmt.Errorf("look up new bridge: %w", err)
	}
	return link, nil
}

// enableIPForward turns on IPv4 forwarding so traffic can route between the
// bridge subnet and the host's external interface.
func enableIPForward() error {
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0644); err != nil {
		return fmt.Errorf("enable ip_forward: %w", err)
	}
	return nil
}
