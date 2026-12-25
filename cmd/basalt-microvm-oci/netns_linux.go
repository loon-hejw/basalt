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

func withNetNS(nsPath string, ignoreOpenErr bool, fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	origNS, err := netns.Get()
	if err != nil {
		return err
	}
	defer origNS.Close()
	targetNS, err := netns.GetFromPath(nsPath)
	if err != nil {
		if ignoreOpenErr {
			return nil
		}
		return fmt.Errorf("open pod netns %q: %w", nsPath, err)
	}
	defer targetNS.Close()
	if err := netns.Set(targetNS); err != nil {
		return err
	}
	defer netns.Set(origNS)
	return fn()
}

func BridgePodNetNS(nsPath, podID string) (*PodNetwork, error) {
	if nsPath == "" {
		return nil, nil
	}
	var pn *PodNetwork
	err := withNetNS(nsPath, false, func() error {
		eth, err := netlink.LinkByName("eth0")
		if err != nil {
			return fmt.Errorf("inspect CNI eth0: %w", err)
		}
		addrs, err := netlink.AddrList(eth, netlink.FAMILY_V4)
		if err != nil || len(addrs) == 0 {
			return errors.New("CNI eth0 has no IPv4 address")
		}
		ones, _ := addrs[0].Mask.Size()
		pn = &PodNetwork{
			TapName: tapNameForPod(podID), GuestIP: addrs[0].IP.String(), PrefixLen: ones,
			MAC: eth.Attrs().HardwareAddr.String(), MTU: eth.Attrs().MTU,
		}
		if routes, err := netlink.RouteList(eth, netlink.FAMILY_V4); err == nil {
			for _, r := range routes {
				if r.Dst == nil && r.Gw != nil {
					pn.Gateway = r.Gw.String()
					break
				}
			}
		}
		tap := &netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: pn.TapName, MTU: pn.MTU}, Mode: netlink.TUNTAP_MODE_TAP}
		if err := netlink.LinkAdd(tap); err != nil {
			return fmt.Errorf("create pod TAP %s: %w", pn.TapName, err)
		}
		if err := netlink.LinkSetUp(tap); err != nil {
			_ = netlink.LinkDel(tap)
			return err
		}
		return nil
	})
	return pn, err
}

func TeardownPodNetNS(nsPath, tapName string) error {
	if nsPath == "" || tapName == "" {
		return nil
	}
	return withNetNS(nsPath, true, func() error {
		if link, err := netlink.LinkByName(tapName); err == nil {
			return netlink.LinkDel(link)
		}
		return nil
	})
}
