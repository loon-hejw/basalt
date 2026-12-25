package guard

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	DefaultRouteProtocol = 188
	RouteProtocol        = DefaultRouteProtocol
)

type SafetyGuard struct {
	allowedPodCIDRs     []netip.Prefix
	allowedServiceCIDRs []netip.Prefix
	hostSubnets         []netip.Prefix
	allowedNamespaces   map[string]bool
	serviceSelector     labels.Selector
	routeProtocol       int
}

func New(scope config.ScopeConfig, hostSubnets []netip.Prefix) (*SafetyGuard, error) {
	proto := cmp.Or(scope.RouteProtocol, DefaultRouteProtocol)
	if proto < 16 || proto > 253 {
		return nil, fmt.Errorf("routeProtocol must be between 16 and 253, got %d", proto)
	}
	pods, err := config.ParseCIDRs("allowedPodCIDR", scope.AllowedPodCIDRs)
	if err != nil {
		return nil, err
	}
	svcs, err := config.ParseCIDRs("allowedServiceCIDR", scope.AllowedServiceCIDRs)
	if err != nil {
		return nil, err
	}
	g := &SafetyGuard{
		allowedPodCIDRs:     pods,
		allowedServiceCIDRs: svcs,
		hostSubnets:         slices.Clone(hostSubnets),
		serviceSelector:     labels.Everything(),
		routeProtocol:       proto,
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
		if g.serviceSelector, err = labels.Parse(scope.ServiceSelector); err != nil {
			return nil, err
		}
	}
	return g, nil
}

func prefixContainedIn(child, parent netip.Prefix) bool {
	return child.Addr().Is4() == parent.Addr().Is4() && child.Bits() >= parent.Bits() && parent.Contains(child.Masked().Addr())
}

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
	for _, allowed := range slices.Concat(g.allowedPodCIDRs, g.allowedServiceCIDRs) {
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
	return (len(g.allowedNamespaces) == 0 || g.allowedNamespaces[namespace]) && g.serviceSelector.Matches(labels.Set(svcLabels))
}

func (g *SafetyGuard) AllowedPodCIDRs() []netip.Prefix     { return slices.Clone(g.allowedPodCIDRs) }
func (g *SafetyGuard) AllowedServiceCIDRs() []netip.Prefix { return slices.Clone(g.allowedServiceCIDRs) }
func (g *SafetyGuard) RouteProtocol() int {
	if g == nil || g.routeProtocol == 0 {
		return DefaultRouteProtocol
	}
	return g.routeProtocol
}
