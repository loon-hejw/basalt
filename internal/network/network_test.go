package network

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestIPAM(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "net")
	ipam := NewIPAM(dir)
	ip1, err := ipam.Allocate("c1")
	if err != nil || ip1 != "172.18.0.2" {
		t.Fatalf("c1 = %q, %v", ip1, err)
	}
	ip2, err := ipam.Allocate("c2")
	if err != nil || ip2 != "172.18.0.3" {
		t.Fatalf("c2 = %q, %v", ip2, err)
	}
	// Persistence across fresh IPAM instance
	if ip3, err := NewIPAM(dir).Allocate("c3"); err != nil || ip3 != "172.18.0.4" {
		t.Fatalf("c3 = %q, %v", ip3, err)
	}
	// Reuse after release
	if err := ipam.Release("c1"); err != nil {
		t.Fatal(err)
	}
	if ip4, err := ipam.Allocate("c4"); err != nil || ip4 != "172.18.0.2" {
		t.Fatalf("c4 after release = %q, %v", ip4, err)
	}
}

func TestParseMacvlanMode(t *testing.T) {
	cfg, ok, err := ParseMacvlanMode("macvlan:eth0,10.216.8.21/24,gw=10.216.8.1")
	if err != nil || !ok || *cfg != (MacvlanConfig{"eth0", "10.216.8.21/24", "10.216.8.21", "10.216.8.1"}) {
		t.Fatalf("with gw: cfg=%+v ok=%v err=%v", cfg, ok, err)
	}
	if cfg, ok, err = ParseMacvlanMode("macvlan:br0,10.242.0.21/24"); err != nil || !ok || cfg.Gateway != "" || cfg.IP != "10.242.0.21" {
		t.Fatalf("without gw: cfg=%+v ok=%v err=%v", cfg, ok, err)
	}
	if cfg, ok, err = ParseMacvlanMode("bridge"); ok || err != nil || cfg != nil {
		t.Fatalf("non-macvlan: cfg=%+v ok=%v err=%v", cfg, ok, err)
	}
	for _, bad := range []string{
		"macvlan", "macvlan:eth0", "macvlan:,10.0.0.2/24", "macvlan:interface_name_too_long,10.0.0.2/24",
		"macvlan:eth0,10.0.0.2/32", "macvlan:eth0,not-a-cidr", "macvlan:eth0,10.0.0.2/24,badopt=1.2.3.4", "macvlan:eth0,10.0.0.2/24,gw=not-an-ip",
	} {
		if _, ok, err := ParseMacvlanMode(bad); !ok || err == nil {
			t.Errorf("expected %q to fail, got ok=%v err=%v", bad, ok, err)
		}
	}
}

func TestPortMappingAndIPTablesArgs(t *testing.T) {
	for _, tc := range []struct {
		in        string
		host, ctr int
		wantErr   bool
	}{
		{"8080:80", 8080, 80, false}, {"80:80", 80, 80, false},
		{"8080", 0, 0, true}, {"a:80", 0, 0, true}, {"8080:b", 0, 0, true}, {"", 0, 0, true},
	} {
		h, c, err := ParsePortMapping(tc.in)
		if (err != nil) != tc.wantErr || (!tc.wantErr && (h != tc.host || c != tc.ctr)) {
			t.Errorf("ParsePortMapping(%q) = (%d,%d,%v)", tc.in, h, c, err)
		}
	}
	if !slices.Equal(masqueradeRuleArgs(), []string{"-t", "nat", "POSTROUTING", "-s", "172.18.0.0/16", "!", "-o", "basalt0", "-j", "MASQUERADE"}) {
		t.Errorf("masqueradeRuleArgs = %v", masqueradeRuleArgs())
	}
	if !slices.Equal(dnatRuleArgs(8080, "172.18.0.2", 80), []string{"-t", "nat", "PREROUTING", "-p", "tcp", "--dport", "8080", "-j", "DNAT", "--to-destination", "172.18.0.2:80"}) {
		t.Errorf("dnatRuleArgs = %v", dnatRuleArgs(8080, "172.18.0.2", 80))
	}
	for _, tc := range []struct {
		verb       string
		args, want []string
	}{
		{"-A", []string{"-t", "nat", "POSTROUTING", "-j", "MASQUERADE"}, []string{"-w", "5", "-t", "nat", "-A", "POSTROUTING", "-j", "MASQUERADE"}},
		{"-C", []string{"-t", "nat", "PREROUTING", "--dport", "8080"}, []string{"-w", "5", "-t", "nat", "-C", "PREROUTING", "--dport", "8080"}},
		{"-D", []string{"-t", "nat", "PREROUTING", "--dport", "8080"}, []string{"-w", "5", "-t", "nat", "-D", "PREROUTING", "--dport", "8080"}},
		{"-A", []string{"FORWARD", "-j", "ACCEPT"}, []string{"-w", "5", "-A", "FORWARD", "-j", "ACCEPT"}},
		{"-D", nil, []string{"-w", "5", "-D"}},
	} {
		if got := withVerb(tc.verb, tc.args); !slices.Equal(got, tc.want) {
			t.Errorf("withVerb(%q, %v) = %v, want %v", tc.verb, tc.args, got, tc.want)
		}
	}
}
