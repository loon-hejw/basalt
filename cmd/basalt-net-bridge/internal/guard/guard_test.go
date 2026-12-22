package guard

import (
	"net/netip"
	"testing"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
)

func TestSafetyGuardEnforcesPrefixAndScope(t *testing.T) {
	hostSub := netip.MustParsePrefix("10.216.8.0/24")
	g, err := New(config.ScopeConfig{
		AllowedPodCIDRs:     []string{"10.42.0.0/16"},
		AllowedServiceCIDRs: []string{"10.43.0.0/16", "10.44.0.0/24"},
		AllowedNamespaces:   []string{"prod", "default"},
		ServiceSelector:     "expose.basalt.io/external-lb=true",
	}, []netip.Prefix{hostSub})
	if err != nil {
		t.Fatal(err)
	}

	if err := g.CheckRoutePrefix(netip.MustParsePrefix("10.42.1.0/24")); err != nil {
		t.Fatalf("expected pod subnet allowed, got %v", err)
	}
	if err := g.CheckRoutePrefix(netip.MustParsePrefix("10.44.0.10/32")); err != nil {
		t.Fatalf("expected svc vip allowed, got %v", err)
	}
	for _, bad := range []string{"0.0.0.0/0", "10.216.8.0/24", "10.216.8.100/32", "192.168.1.0/24"} {
		if err := g.CheckRoutePrefix(netip.MustParsePrefix(bad)); err == nil {
			t.Errorf("expected prefix %s to be rejected", bad)
		}
	}
	if !g.AllowService("prod", map[string]string{"expose.basalt.io/external-lb": "true"}) {
		t.Fatal("expected matching prod service allowed")
	}
	if g.AllowService("agent-sandboxes", map[string]string{"expose.basalt.io/external-lb": "true"}) {
		t.Fatal("expected agent-sandboxes namespace denied")
	}
	if g.AllowService("prod", map[string]string{"app": "internal"}) {
		t.Fatal("expected unlabeled service denied")
	}
	if g.RouteProtocol() != DefaultRouteProtocol {
		t.Fatalf("expected default route protocol %d, got %d", DefaultRouteProtocol, g.RouteProtocol())
	}
	g2, err := New(config.ScopeConfig{
		AllowedPodCIDRs: []string{"10.52.0.0/16"},
		RouteProtocol:   189,
	}, nil)
	if err != nil || g2.RouteProtocol() != 189 {
		t.Fatalf("expected custom route protocol 189, got err=%v proto=%d", err, g2.RouteProtocol())
	}
}
