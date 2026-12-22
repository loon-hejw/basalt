package network

import (
	"fmt"
	"net/netip"
	"strings"
)

// Mode values for a container's network.
const (
	ModeBridge  = "bridge"
	ModeHost    = "host"
	ModeMacvlan = "macvlan"
	ModeNone    = "none"
	ModeEgress  = "egress"
)

// MacvlanConfig describes a macvlan interface attached to a host parent link.
// Syntax: macvlan:<parent>,<ip>/<prefix>[,gw=<gateway>]
type MacvlanConfig struct {
	Parent  string
	CIDR    string
	IP      string
	Gateway string
}

// IsMacvlanMode reports whether mode specifies a macvlan network.
func IsMacvlanMode(mode string) bool {
	return mode == ModeMacvlan || strings.HasPrefix(mode, ModeMacvlan+":")
}

// ParseMacvlanMode parses a macvlan network mode string. It returns ok=false
// when mode is not a macvlan spec.
func ParseMacvlanMode(mode string) (*MacvlanConfig, bool, error) {
	if !IsMacvlanMode(mode) {
		return nil, false, nil
	}
	if !strings.HasPrefix(mode, ModeMacvlan+":") {
		return nil, true, fmt.Errorf("macvlan network requires macvlan:<parent>,<ip>/<prefix>[,gw=<gateway>]")
	}
	rest := strings.TrimPrefix(mode, ModeMacvlan+":")
	parts := strings.Split(rest, ",")
	if len(parts) < 2 || len(parts) > 3 {
		return nil, true, fmt.Errorf("invalid macvlan spec %q: expected macvlan:<parent>,<ip>/<prefix>[,gw=<gateway>]", mode)
	}
	parent := strings.TrimSpace(parts[0])
	if parent == "" || len(parent) > 15 || strings.ContainsAny(parent, " \t\r\n/") {
		return nil, true, fmt.Errorf("invalid macvlan parent interface %q", parent)
	}
	cidrRaw := strings.TrimSpace(parts[1])
	prefix, err := netip.ParsePrefix(cidrRaw)
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() <= 0 || prefix.Bits() >= 32 {
		return nil, true, fmt.Errorf("invalid macvlan IPv4 CIDR %q", cidrRaw)
	}
	cfg := &MacvlanConfig{
		Parent: parent,
		CIDR:   cidrRaw,
		IP:     prefix.Addr().String(),
	}
	if len(parts) == 3 {
		opt := strings.TrimSpace(parts[2])
		if !strings.HasPrefix(opt, "gw=") {
			return nil, true, fmt.Errorf("unknown macvlan option %q (expected gw=<gateway>)", opt)
		}
		gwRaw := strings.TrimPrefix(opt, "gw=")
		gw, err := netip.ParseAddr(gwRaw)
		if err != nil || !gw.Is4() {
			return nil, true, fmt.Errorf("invalid macvlan IPv4 gateway %q", gwRaw)
		}
		cfg.Gateway = gw.String()
	}
	return cfg, true, nil
}
