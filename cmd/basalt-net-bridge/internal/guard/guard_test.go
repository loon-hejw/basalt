package guard

import (
	"net/netip"
	"testing"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
)

func TestSafetyGuardEnforcesPrefixAndScope(t *testing.T) {
	g, err := New(config.ScopeConfig{
		AllowedPodCIDRs:     []string{"10.42.0.0/16"},
		AllowedServiceCIDRs: []string{"10.43.0.0/16", "10.44.0.0/24"},
		AllowedNamespaces:   []string{"prod", "default"},
		ServiceSelector:     "expose.basalt.io/external-lb=true",
	}, []netip.Prefix{netip.MustParsePrefix("10.216.8.0/24")})
	if err != nil {
		t.Fatal(err)
	}
	for _, ok := range []string{"10.42.1.0/24", "10.44.0.10/32"} {
		if err := g.CheckRoutePrefix(netip.MustParsePrefix(ok)); err != nil {
			t.Fatalf("expected %s allowed, got %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0/0", "10.216.8.0/24", "10.216.8.100/32", "192.168.1.0/24"} {
		if err := g.CheckRoutePrefix(netip.MustParsePrefix(bad)); err == nil {
			t.Errorf("expected prefix %s to be rejected", bad)
		}
	}
	if !g.AllowService("prod", map[string]string{"expose.basalt.io/external-lb": "true"}) ||
		g.AllowService("agent-sandboxes", map[string]string{"expose.basalt.io/external-lb": "true"}) ||
		g.AllowService("prod", map[string]string{"app": "internal"}) {
		t.Fatal("unexpected AllowService result")
	}
	if g.RouteProtocol() != DefaultRouteProtocol {
		t.Fatalf("expected default route protocol %d, got %d", DefaultRouteProtocol, g.RouteProtocol())
	}
	if g2, err := New(config.ScopeConfig{AllowedPodCIDRs: []string{"10.52.0.0/16"}, RouteProtocol: 189}, nil); err != nil || g2.RouteProtocol() != 189 {
		t.Fatalf("expected custom route protocol 189, got err=%v", err)
	}
}
