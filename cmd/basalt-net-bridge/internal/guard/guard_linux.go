//go:build linux

package guard

import (
	"errors"
	"net/netip"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// DiscoverHostSubnets returns IPv4 subnets attached to non-loopback,
// non-bridge-owned host interfaces so SafetyGuard prevents accidental overlap.
func DiscoverHostSubnets(ignoreIfaces ...string) ([]netip.Prefix, error) {
	ignored := map[string]bool{"lo": true}
	for _, n := range ignoreIfaces {
		if n != "" {
			ignored[n] = true
		}
	}
	links, err := netlink.LinkList()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, l := range links {
		name := l.Attrs().Name
		if ignored[name] || strings.HasPrefix(name, "flannel.") || strings.HasPrefix(name, "vxlan.") || strings.HasPrefix(name, "kube-ipvs") || strings.HasPrefix(name, "wg-basalt") || name == "tunl0" {
			continue
		}
		addrs, err := netlink.AddrList(l, unix.AF_INET)
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if a.IPNet == nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(a.IPNet.IP.To4())
			if !ok {
				continue
			}
			ones, _ := a.IPNet.Mask.Size()
			if ones > 0 && ones < 32 {
				out = append(out, netip.PrefixFrom(addr, ones).Masked())
			}
		}
	}
	return out, nil
}

// CleanupOwnedRoutes removes all IPv4 routes tagged with the given route
// protocol number (defaulting to DefaultRouteProtocol when proto <= 0).
func CleanupOwnedRoutes(proto int) error {
	if proto <= 0 {
		proto = DefaultRouteProtocol
	}
	filter := &netlink.Route{Protocol: netlink.RouteProtocol(proto)}
	routes, err := netlink.RouteListFiltered(unix.AF_INET, filter, netlink.RT_FILTER_PROTOCOL)
	if err != nil {
		return err
	}
	var errs error
	for i := range routes {
		if err := netlink.RouteDel(&routes[i]); err != nil && !errors.Is(err, unix.ESRCH) {
			errs = errors.Join(errs, err)
		}
	}
	return errs
}
