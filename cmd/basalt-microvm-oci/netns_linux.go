//go:build linux

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

type PodNetwork struct {
	TapName   string `json:"tap_name"`
	GuestIP   string `json:"guest_ip"`
	PrefixLen int    `json:"prefix_len"`
	Gateway   string `json:"gateway,omitempty"`
	MAC       string `json:"mac,omitempty"`
	MTU       int    `json:"mtu,omitempty"`
}

func tapNameForPod(podID string) string {
	sum := sha256.Sum256([]byte(podID))
	return "tap-" + hex.EncodeToString(sum[:5])
}

// BridgePodNetNS enters containerd's CNI network namespace, inspects eth0, and
// creates a TAP interface + L2 bridge connecting the CNI veth to Firecracker virtio-net.
func BridgePodNetNS(nsPath, podID string) (*PodNetwork, error) {
	if nsPath == "" {
		return nil, nil
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	origNS, err := netns.Get()
	if err != nil {
		return nil, err
	}
	defer origNS.Close()

	targetNS, err := netns.GetFromPath(nsPath)
	if err != nil {
		return nil, fmt.Errorf("open pod netns %q: %w", nsPath, err)
	}
	defer targetNS.Close()

	if err := netns.Set(targetNS); err != nil {
		return nil, err
	}
	defer netns.Set(origNS)

	eth, err := netlink.LinkByName("eth0")
	if err != nil {
		return nil, fmt.Errorf("inspect CNI eth0: %w", err)
	}
	addrs, err := netlink.AddrList(eth, netlink.FAMILY_V4)
	if err != nil || len(addrs) == 0 {
		return nil, errors.New("CNI eth0 has no IPv4 address")
	}
	ones, _ := addrs[0].Mask.Size()
	pn := &PodNetwork{
		TapName:   tapNameForPod(podID),
		GuestIP:   addrs[0].IP.String(),
		PrefixLen: ones,
		MAC:       eth.Attrs().HardwareAddr.String(),
		MTU:       eth.Attrs().MTU,
	}
	if routes, err := netlink.RouteList(eth, netlink.FAMILY_V4); err == nil {
		for _, r := range routes {
			if r.Dst == nil && r.Gw != nil {
				pn.Gateway = r.Gw.String()
				break
			}
		}
	}

	tap := &netlink.Tuntap{
		LinkAttrs: netlink.LinkAttrs{Name: pn.TapName, MTU: pn.MTU},
		Mode:      netlink.TUNTAP_MODE_TAP,
	}
	if err := netlink.LinkAdd(tap); err != nil {
		return nil, fmt.Errorf("create pod TAP %s: %w", pn.TapName, err)
	}
	if err := netlink.LinkSetUp(tap); err != nil {
		_ = netlink.LinkDel(tap)
		return nil, err
	}
	return pn, nil
}

// TeardownPodNetNS removes the pod TAP interface inside the CNI network namespace.
func TeardownPodNetNS(nsPath, tapName string) error {
	if nsPath == "" || tapName == "" {
		return nil
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	origNS, err := netns.Get()
	if err != nil {
		return err
	}
	defer origNS.Close()

	targetNS, err := netns.GetFromPath(nsPath)
	if err != nil {
		return nil
	}
	defer targetNS.Close()

	if err := netns.Set(targetNS); err != nil {
		return err
	}
	defer netns.Set(origNS)

	if link, err := netlink.LinkByName(tapName); err == nil {
		return netlink.LinkDel(link)
	}
	return nil
}
