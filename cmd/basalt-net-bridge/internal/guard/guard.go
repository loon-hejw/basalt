package guard

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"k8s.io/apimachinery/pkg/labels"
)

// DefaultRouteProtocol (RTPROT_BASALT) is the default kernel route protocol
// tag used by basalt-net-bridge so startup/shutdown GC only removes routes it
// owns and never touches host physical routes, Docker bridges, or BIRD routes.
const DefaultRouteProtocol = 188

// RouteProtocol is kept as an alias for DefaultRouteProtocol.
const RouteProtocol = DefaultRouteProtocol

type SafetyGuard struct {
	allowedPodCIDRs     []netip.Prefix
	allowedServiceCIDRs []netip.Prefix
	hostSubnets         []netip.Prefix
	allowedNamespaces   map[string]bool
	serviceSelector     labels.Selector
	routeProtocol       int
}

func New(scope config.ScopeConfig, hostSubnets []netip.Prefix) (*SafetyGuard, error) {
	proto := scope.RouteProtocol
	if proto == 0 {
		proto = DefaultRouteProtocol
	}
	if proto < 16 || proto > 253 {
		return nil, fmt.Errorf("routeProtocol must be between 16 and 253, got %d", proto)
	}
	g := &SafetyGuard{
		hostSubnets:     slices.Clone(hostSubnets),
		serviceSelector: labels.Everything(),
		routeProtocol:   proto,
	}
	for _, raw := range scope.AllowedPodCIDRs {
		p, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil || p.Bits() == 0 {
			return nil, fmt.Errorf("invalid allowedPodCIDR %q", raw)
		}
		g.allowedPodCIDRs = append(g.allowedPodCIDRs, p.Masked())
	}
	for _, raw := range scope.AllowedServiceCIDRs {
		p, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil || p.Bits() == 0 {
			return nil, fmt.Errorf("invalid allowedServiceCIDR %q", raw)
		}
		g.allowedServiceCIDRs = append(g.allowedServiceCIDRs, p.Masked())
	}
	if len(scope.AllowedNamespaces) > 0 {
		g.allowedNamespaces = make(map[string]bool, len(scope.AllowedNamespaces))
		for _, ns := range scope.AllowedNamespaces {
			if s := strings.TrimSpace(ns); s != "" {
				g.allowedNamespaces[s] = true
			}
		}
	}
	if strings.TrimSpace(scope.ServiceSelector) != "" {
		sel, err := labels.Parse(scope.ServiceSelector)
		if err != nil {
			return nil, err
		}
		g.serviceSelector = sel
	}
	return g, nil
}

func prefixContainedIn(child, parent netip.Prefix) bool {
	if child.Addr().Is4() != parent.Addr().Is4() {
		return false
	}
	return child.Bits() >= parent.Bits() && parent.Contains(child.Masked().Addr())
}

// CheckRoutePrefix verifies that a candidate route prefix is non-default,
// does not overlap any host physical subnet, and falls strictly inside the
// configured allowedPodCIDRs or allowedServiceCIDRs.
func (g *SafetyGuard) CheckRoutePrefix(p netip.Prefix) error {
	if !p.IsValid() || p.Bits() == 0 {
		return errors.New("refusing invalid or default route prefix")
	}
	p = p.Masked()
	for _, host := range g.hostSubnets {
		if host.Overlaps(p) {
			return fmt.Errorf("route prefix %s overlaps host subnet %s", p, host)
		}
	}
	for _, allowed := range g.allowedPodCIDRs {
		if prefixContainedIn(p, allowed) {
			return nil
		}
	}
	for _, allowed := range g.allowedServiceCIDRs {
		if prefixContainedIn(p, allowed) {
			return nil
		}
	}
	return fmt.Errorf("route prefix %s is outside allowed scope CIDRs", p)
}

func (g *SafetyGuard) CheckServiceIP(ip netip.Addr) error {
	if !ip.IsValid() || !ip.Is4() {
		return fmt.Errorf("invalid IPv4 service IP %v", ip)
	}
	for _, allowed := range g.allowedServiceCIDRs {
		if allowed.Contains(ip) {
			return nil
		}
	}
	return fmt.Errorf("service IP %s is outside allowedServiceCIDRs", ip)
}

func (g *SafetyGuard) AllowService(namespace string, svcLabels map[string]string) bool {
	if len(g.allowedNamespaces) > 0 && !g.allowedNamespaces[namespace] {
		return false
	}
	return g.serviceSelector.Matches(labels.Set(svcLabels))
}

func (g *SafetyGuard) AllowedPodCIDRs() []netip.Prefix {
	return slices.Clone(g.allowedPodCIDRs)
}

func (g *SafetyGuard) AllowedServiceCIDRs() []netip.Prefix {
	return slices.Clone(g.allowedServiceCIDRs)
}

func (g *SafetyGuard) RouteProtocol() int {
	if g == nil || g.routeProtocol == 0 {
		return DefaultRouteProtocol
	}
	return g.routeProtocol
}
