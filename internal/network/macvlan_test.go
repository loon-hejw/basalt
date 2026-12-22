package network

import "testing"

func TestParseMacvlanMode(t *testing.T) {
	cfg, ok, err := ParseMacvlanMode("macvlan:eth0,10.216.8.21/24,gw=10.216.8.1")
	if err != nil || !ok {
		t.Fatalf("expected valid macvlan with gw, got ok=%v err=%v", ok, err)
	}
	if cfg.Parent != "eth0" || cfg.CIDR != "10.216.8.21/24" || cfg.IP != "10.216.8.21" || cfg.Gateway != "10.216.8.1" {
		t.Fatalf("unexpected macvlan config: %+v", cfg)
	}

	cfg, ok, err = ParseMacvlanMode("macvlan:br0,10.242.0.21/24")
	if err != nil || !ok || cfg.Gateway != "" || cfg.IP != "10.242.0.21" {
		t.Fatalf("expected valid macvlan without gw, got cfg=%+v ok=%v err=%v", cfg, ok, err)
	}

	if cfg, ok, err := ParseMacvlanMode("bridge"); ok || err != nil || cfg != nil {
		t.Fatalf("expected non-macvlan to return ok=false, got cfg=%+v ok=%v err=%v", cfg, ok, err)
	}

	for _, bad := range []string{
		"macvlan",
		"macvlan:eth0",
		"macvlan:,10.0.0.2/24",
		"macvlan:interface_name_too_long,10.0.0.2/24",
		"macvlan:eth0,10.0.0.2/32",
		"macvlan:eth0,not-a-cidr",
		"macvlan:eth0,10.0.0.2/24,badopt=1.2.3.4",
		"macvlan:eth0,10.0.0.2/24,gw=not-an-ip",
	} {
		if _, ok, err := ParseMacvlanMode(bad); !ok || err == nil {
			t.Errorf("expected %q to fail macvlan parse, got ok=%v err=%v", bad, ok, err)
		}
	}
}
