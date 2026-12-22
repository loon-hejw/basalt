//go:build linux

package serviceplane

import (
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

type linuxIPVSCommander struct{}

func defaultIPVSCommander() IPVSCommander { return linuxIPVSCommander{} }

func (linuxIPVSCommander) EnsureDummyInterface(name string) error {
	l, err := netlink.LinkByName(name)
	if err != nil {
		dummy := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}
		if addErr := netlink.LinkAdd(dummy); addErr != nil {
			return addErr
		}
		l, err = netlink.LinkByName(name)
		if err != nil {
			return err
		}
	}
	return netlink.LinkSetUp(l)
}

func (linuxIPVSCommander) AddDummyIP(iface string, ip, preferredSrc netip.Addr) error {
	l, err := netlink.LinkByName(iface)
	if err != nil {
		return err
	}
	ipNet := &net.IPNet{IP: net.IP(ip.AsSlice()), Mask: net.CIDRMask(32, 32)}
	addr := &netlink.Addr{IPNet: ipNet}
	if err := netlink.AddrReplace(l, addr); err != nil {
		return err
	}
	if preferredSrc.IsValid() {
		localRoute := &netlink.Route{
			Table:     unix.RT_TABLE_LOCAL,
			Type:      unix.RTN_LOCAL,
			LinkIndex: l.Attrs().Index,
			Scope:     netlink.SCOPE_HOST,
			Protocol:  unix.RTPROT_KERNEL,
			Dst:       ipNet,
			Src:       net.IP(preferredSrc.AsSlice()),
		}
		if err := netlink.RouteReplace(localRoute); err != nil {
			return fmt.Errorf("set local prefsrc %s for %s: %w", preferredSrc, ip, err)
		}
	}
	return nil
}

func (linuxIPVSCommander) DelDummyIP(iface string, ip netip.Addr) error {
	l, err := netlink.LinkByName(iface)
	if err != nil {
		return nil
	}
	addr := &netlink.Addr{IPNet: &net.IPNet{IP: net.IP(ip.AsSlice()), Mask: net.CIDRMask(32, 32)}}
	_ = netlink.AddrDel(l, addr)
	return nil
}

func (linuxIPVSCommander) DeleteDummyInterface(name string) error {
	l, err := netlink.LinkByName(name)
	if err != nil {
		return nil
	}
	return netlink.LinkDel(l)
}

func protoFlag(proto string) string {
	if strings.EqualFold(proto, "UDP") {
		return "-u"
	}
	return "-t"
}

func (linuxIPVSCommander) AddService(proto string, ip netip.Addr, port int32, scheduler string) error {
	target := fmt.Sprintf("%s:%d", ip, port)
	out, err := exec.Command("ipvsadm", "-A", protoFlag(proto), target, "-s", scheduler).CombinedOutput()
	if err != nil && !strings.Contains(string(out), "Service already exists") {
		return fmt.Errorf("ipvsadm -A %s: %w: %s", target, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (linuxIPVSCommander) DelService(proto string, ip netip.Addr, port int32) error {
	target := fmt.Sprintf("%s:%d", ip, port)
	out, err := exec.Command("ipvsadm", "-D", protoFlag(proto), target).CombinedOutput()
	if err != nil && !strings.Contains(string(out), "No such service") {
		return fmt.Errorf("ipvsadm -D %s: %w: %s", target, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (linuxIPVSCommander) AddDest(proto string, vip netip.Addr, vport int32, rip netip.Addr, rport int32, weight int) error {
	svc := fmt.Sprintf("%s:%d", vip, vport)
	dst := fmt.Sprintf("%s:%d", rip, rport)
	out, err := exec.Command("ipvsadm", "-a", protoFlag(proto), svc, "-r", dst, "-m", "-w", strconv.Itoa(weight)).CombinedOutput()
	if err != nil && !strings.Contains(string(out), "Destination already exists") {
		return fmt.Errorf("ipvsadm -a %s -> %s: %w: %s", svc, dst, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (linuxIPVSCommander) DelDest(proto string, vip netip.Addr, vport int32, rip netip.Addr, rport int32) error {
	svc := fmt.Sprintf("%s:%d", vip, vport)
	dst := fmt.Sprintf("%s:%d", rip, rport)
	out, err := exec.Command("ipvsadm", "-d", protoFlag(proto), svc, "-r", dst).CombinedOutput()
	if err != nil && !strings.Contains(string(out), "No such destination") {
		return fmt.Errorf("ipvsadm -d %s -> %s: %w: %s", svc, dst, err, strings.TrimSpace(string(out)))
	}
	return nil
}
