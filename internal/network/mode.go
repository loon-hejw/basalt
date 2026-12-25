package network

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

const (
	ModeBridge  = "bridge"
	ModeHost    = "host"
	ModeMacvlan = "macvlan"
	ModeNone    = "none"
	ModeEgress  = "egress"
)

type MacvlanConfig struct{ Parent, CIDR, IP, Gateway string }

type PortMapping struct {
	Host      int `json:"host"`
	Container int `json:"container"`
}

func IsMacvlanMode(mode string) bool {
	return mode == ModeMacvlan || strings.HasPrefix(mode, ModeMacvlan+":")
}

func ParseMacvlanMode(mode string) (*MacvlanConfig, bool, error) {
	if !IsMacvlanMode(mode) {
		return nil, false, nil
	}
	rest, ok := strings.CutPrefix(mode, ModeMacvlan+":")
	if !ok {
		return nil, true, fmt.Errorf("macvlan network requires macvlan:<parent>,<ip>/<prefix>[,gw=<gateway>]")
	}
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
	cfg := &MacvlanConfig{Parent: parent, CIDR: cidrRaw, IP: prefix.Addr().String()}
	if len(parts) == 3 {
		gwRaw, ok := strings.CutPrefix(strings.TrimSpace(parts[2]), "gw=")
		if !ok {
			return nil, true, fmt.Errorf("unknown macvlan option %q (expected gw=<gateway>)", strings.TrimSpace(parts[2]))
		}
		gw, err := netip.ParseAddr(gwRaw)
		if err != nil || !gw.Is4() {
			return nil, true, fmt.Errorf("invalid macvlan IPv4 gateway %q", gwRaw)
		}
		cfg.Gateway = gw.String()
	}
	return cfg, true, nil
}

func ParsePortMapping(s string) (int, int, error) {
	hRaw, cRaw, ok := strings.Cut(s, ":")
	if !ok || strings.Contains(cRaw, ":") {
		return 0, 0, fmt.Errorf("invalid port mapping %q (want host:container)", s)
	}
	host, err := strconv.Atoi(hRaw)
	if err != nil || host <= 0 || host > 65535 {
		return 0, 0, fmt.Errorf("invalid host port in %q", s)
	}
	ctr, err := strconv.Atoi(cRaw)
	if err != nil || ctr <= 0 || ctr > 65535 {
		return 0, 0, fmt.Errorf("invalid container port in %q", s)
	}
	return host, ctr, nil
}

func masqueradeRuleArgs() []string {
	return []string{"-t", "nat", "POSTROUTING", "-s", subnetCIDR, "!", "-o", bridgeName, "-j", "MASQUERADE"}
}

func dnatRuleArgs(hostPort int, containerIP string, containerPort int) []string {
	return []string{"-t", "nat", "PREROUTING", "-p", "tcp", "--dport", strconv.Itoa(hostPort), "-j", "DNAT", "--to-destination", fmt.Sprintf("%s:%d", containerIP, containerPort)}
}

func withVerb(verb string, args []string) []string {
	out := []string{"-w", "5"}
	if len(args) >= 2 && args[0] == "-t" {
		out = append(out, args[:2]...)
		args = args[2:]
	}
	return append(append(out, verb), args...)
}
