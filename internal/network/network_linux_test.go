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
	t.Setenv("PATH", bin)
	log := filepath.Join(bin, "calls")
	t.Setenv("IPTABLES_TEST_LOG", log)
	script := `#!/bin/sh
echo "$*" >> "$IPTABLES_TEST_LOG"
case "$5" in
  -C) exit "$IPTABLES_TEST_CHECK" ;;
  -A) exit 0 ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "iptables"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IPTABLES_TEST_CHECK", "4")
	var exit *exec.ExitError
	if err := EnsureMasquerade(); !errors.As(err, &exit) || exit.ExitCode() != 4 {
		t.Fatalf("lock timeout: %v", err)
	}
	check := strings.Join(withVerb("-C", masqueradeRuleArgs()), " ") + "\n"
	if data, err := os.ReadFile(log); err != nil || string(data) != check {
		t.Fatalf("unexpected commands after lock timeout: %q, %v", data, err)
	}
	t.Setenv("IPTABLES_TEST_CHECK", "1")
	if err := EnsureMasquerade(); err != nil {
		t.Fatal(err)
	}
	add := strings.Join(withVerb("-A", masqueradeRuleArgs()), " ") + "\n"
	if data, err := os.ReadFile(log); err != nil || string(data) != check+check+add {
		t.Fatalf("missing rule was not added: %q, %v", data, err)
	}
}

func TestTeardownRetainsAddressUntilPortRulesAreRemoved(t *testing.T) {
	root := t.TempDir()
	ipam := NewIPAM(filepath.Join(root, "network"))
	ip, err := ipam.Allocate("test")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	ports := []PortMapping{{Host: 8080, Container: 80}}
	if err := Teardown(root, "test", "", ip, ports); err == nil {
		t.Fatal("teardown succeeded with iptables unavailable")
	}
	allocations, err := ipam.load()
	if err != nil || allocations["test"] != ip {
		t.Fatalf("lost address after failed teardown: %v %v", allocations, err)
	}
	if err := os.WriteFile(filepath.Join(bin, "iptables"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := Teardown(root, "test", "", ip, ports); err != nil {
		t.Fatal(err)
	}
	allocations, err = ipam.load()
	if err != nil || len(allocations) != 0 {
		t.Fatalf("address still reserved after retry: %v %v", allocations, err)
	}
}

func TestSetupHostModeNoOpAndRejectsPorts(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	res, err := Setup(t.TempDir(), Request{ContainerID: "c1", PID: 1, Mode: ModeHost})
	if err != nil {
		t.Fatalf("host mode setup failed: %v", err)
	}
	if res == nil || res.IP != "" || res.HostVeth != "" || len(res.Ports) != 0 {
		t.Fatalf("unexpected host mode result: %+v", res)
	}
	if _, err := Setup(t.TempDir(), Request{
		ContainerID: "c1",
		PID:         1,
		Mode:        ModeHost,
		Ports:       []PortMapping{{Host: 8080, Container: 80}},
	}); err == nil {
		t.Fatal("expected host mode with published ports to be rejected")
	}
	if _, err := Setup(t.TempDir(), Request{
		ContainerID: "c1",
		PID:         1,
		Mode:        "macvlan:eth0,10.242.0.21/24",
		Ports:       []PortMapping{{Host: 8080, Container: 80}},
	}); err == nil {
		t.Fatal("expected macvlan mode with published ports to be rejected")
	}
}
