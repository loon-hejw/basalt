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

func hostIPNet(ip netip.Addr) *net.IPNet {
	return &net.IPNet{IP: net.IP(ip.AsSlice()), Mask: net.CIDRMask(32, 32)}
}

func (linuxIPVSCommander) EnsureDummyInterface(name string) error {
	l, err := netlink.LinkByName(name)
	if err != nil {
		if addErr := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}); addErr != nil {
			return addErr
		}
		if l, err = netlink.LinkByName(name); err != nil {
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
	ipNet := hostIPNet(ip)
	if err := netlink.AddrReplace(l, &netlink.Addr{IPNet: ipNet}); err != nil {
		return err
	}
	if preferredSrc.IsValid() {
		if err := netlink.RouteReplace(&netlink.Route{
			Table: unix.RT_TABLE_LOCAL, Type: unix.RTN_LOCAL, LinkIndex: l.Attrs().Index,
			Scope: netlink.SCOPE_HOST, Protocol: unix.RTPROT_KERNEL, Dst: ipNet, Src: net.IP(preferredSrc.AsSlice()),
		}); err != nil {
			return fmt.Errorf("set local prefsrc %s for %s: %w", preferredSrc, ip, err)
		}
	}
	return nil
}

func (linuxIPVSCommander) DelDummyIP(iface string, ip netip.Addr) error {
	if l, err := netlink.LinkByName(iface); err == nil {
		_ = netlink.AddrDel(l, &netlink.Addr{IPNet: hostIPNet(ip)})
	}
	return nil
}

func (linuxIPVSCommander) DeleteDummyInterface(name string) error {
	if l, err := netlink.LinkByName(name); err == nil {
		return netlink.LinkDel(l)
	}
	return nil
}

func runIPVSAdm(ignore, proto string, args ...string) error {
	flag := "-t"
	if strings.EqualFold(proto, "UDP") {
		flag = "-u"
	}
	full := append([]string{args[0], flag}, args[1:]...)
	if out, err := exec.Command("ipvsadm", full...).CombinedOutput(); err != nil && (ignore == "" || !strings.Contains(string(out), ignore)) {
		return fmt.Errorf("ipvsadm %s: %w: %s", strings.Join(full, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (linuxIPVSCommander) AddService(proto string, ip netip.Addr, port int32, scheduler string) error {
	return runIPVSAdm("Service already exists", proto, "-A", fmt.Sprintf("%s:%d", ip, port), "-s", scheduler)
}
func (linuxIPVSCommander) DelService(proto string, ip netip.Addr, port int32) error {
	return runIPVSAdm("No such service", proto, "-D", fmt.Sprintf("%s:%d", ip, port))
}
func (linuxIPVSCommander) AddDest(proto string, vip netip.Addr, vport int32, rip netip.Addr, rport int32, weight int) error {
	return runIPVSAdm("Destination already exists", proto, "-a", fmt.Sprintf("%s:%d", vip, vport), "-r", fmt.Sprintf("%s:%d", rip, rport), "-m", "-w", strconv.Itoa(weight))
}
func (linuxIPVSCommander) DelDest(proto string, vip netip.Addr, vport int32, rip netip.Addr, rport int32) error {
	return runIPVSAdm("No such destination", proto, "-d", fmt.Sprintf("%s:%d", vip, vport), "-r", fmt.Sprintf("%s:%d", rip, rport))
}
