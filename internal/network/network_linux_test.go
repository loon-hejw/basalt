package network

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureMasqueradeStopsOnLockTimeout(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "calls")
	t.Setenv("PATH", bin)
	t.Setenv("IPTABLES_TEST_LOG", log)
	if err := os.WriteFile(filepath.Join(bin, "iptables"), []byte("#!/bin/sh\necho \"$*\" >> \"$IPTABLES_TEST_LOG\"\ncase \"$5\" in\n  -C) exit \"$IPTABLES_TEST_CHECK\" ;;\n  -A) exit 0 ;;\n  *) exit 2 ;;\nesac\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IPTABLES_TEST_CHECK", "4")
	var exit *exec.ExitError
	if err := EnsureMasquerade(); !errors.As(err, &exit) || exit.ExitCode() != 4 {
		t.Fatalf("lock timeout: %v", err)
	}
	check := strings.Join(withVerb("-C", masqueradeRuleArgs()), " ") + "\n"
	if data, err := os.ReadFile(log); err != nil || string(data) != check {
		t.Fatalf("unexpected commands: %q, %v", data, err)
	}
	t.Setenv("IPTABLES_TEST_CHECK", "1")
	if err := EnsureMasquerade(); err != nil {
		t.Fatal(err)
	}
	add := strings.Join(withVerb("-A", masqueradeRuleArgs()), " ") + "\n"
	if data, err := os.ReadFile(log); err != nil || string(data) != check+check+add {
		t.Fatalf("missing rule not added: %q, %v", data, err)
	}
}

func TestTeardownRetainsAddressUntilPortRulesAreRemoved(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	ipam := NewIPAM(filepath.Join(root, "network"))
	ip, err := ipam.Allocate("test")
	if err != nil {
		t.Fatal(err)
	}
	ports := []PortMapping{{Host: 8080, Container: 80}}
	if err := Teardown(root, "test", "", ip, ports); err == nil {
		t.Fatal("teardown succeeded with iptables unavailable")
	}
	if allocs, err := ipam.load(); err != nil || allocs["test"] != ip {
		t.Fatalf("lost address: %v %v", allocs, err)
	}
	if err := os.WriteFile(filepath.Join(bin, "iptables"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := Teardown(root, "test", "", ip, ports); err != nil {
		t.Fatal(err)
	}
	if allocs, err := ipam.load(); err != nil || len(allocs) != 0 {
		t.Fatalf("address still reserved: %v %v", allocs, err)
	}
}

func TestSetupHostModeNoOpAndRejectsPorts(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	res, err := Setup(t.TempDir(), Request{ContainerID: "c1", PID: 1, Mode: ModeHost})
	if err != nil || res == nil || res.IP != "" || res.HostVeth != "" || len(res.Ports) != 0 {
		t.Fatalf("host mode: res=%+v err=%v", res, err)
	}
	for _, mode := range []string{ModeHost, "macvlan:eth0,10.242.0.21/24"} {
		if _, err := Setup(t.TempDir(), Request{ContainerID: "c1", PID: 1, Mode: mode, Ports: []PortMapping{{Host: 8080, Container: 80}}}); err == nil {
			t.Fatalf("expected %s with ports to fail", mode)
		}
	}
}
