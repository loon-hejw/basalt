package policy

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestNormalizeCapabilities(t *testing.T) {
	if got, err := NormalizeCapabilities(nil); err != nil || got != nil {
		t.Fatalf("empty: got=%v err=%v", got, err)
	}
	got, err := NormalizeCapabilities([]string{"net_admin", "CAP_NET_RAW,net_bind_service", "NET_ADMIN", "setuid,setgid", "KILL"})
	want := []string{"CAP_KILL", "CAP_NET_ADMIN", "CAP_NET_BIND_SERVICE", "CAP_NET_RAW", "CAP_SETGID", "CAP_SETUID"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v (%v), want %v", got, err, want)
	}
	for _, bad := range [][]string{{"ALL"}, {"CAP_SYS_ADMIN"}, {"SYS_PTRACE"}, {"CAP_DAC_OVERRIDE"}, {""}, {"NET_ADMIN,"}, {"NET_ADMIN,CAP_SYS_MODULE"}} {
		if _, err := NormalizeCapabilities(bad); err == nil {
			t.Errorf("expected error for %v", bad)
		}
	}
}

func TestCredentialCeilingSurvivesRoundTrip(t *testing.T) {
	request := &Policy{Version: 1, AllowDomains: []string{"api.example.org"}, Secrets: []string{"BUILD_TOKEN"}}
	for _, secrets := range [][]string{nil, {}} {
		data, err := json.Marshal(Policy{Version: 1, Secrets: secrets})
		if err != nil {
			t.Fatal(err)
		}
		var ceiling Policy
		if err = json.Unmarshal(data, &ceiling); err != nil {
			t.Fatal(err)
		}
		if _, err = Restrict(request, &ceiling); err == nil {
			t.Fatal("credential granted by empty ceiling")
		}
	}
	ceiling := &Policy{Version: 1, AllowDomains: []string{"API.EXAMPLE.ORG."}, Secrets: []string{"BUILD_TOKEN"}}
	if _, err := Restrict(request, ceiling); err != nil {
		t.Fatal(err)
	}
	if ceiling.AllowDomains[0] != "API.EXAMPLE.ORG." || request.Network != "" {
		t.Fatal("caller-owned policy changed")
	}
}

func TestMasksRequireStableAncestors(t *testing.T) {
	for _, tc := range []struct {
		path         string
		writable, ok bool
	}{
		{"/workspace/account", false, true}, {"/project/account/private", false, false},
		{"/workspace/nested/private", false, false}, {"/cache/nested/private", false, false},
		{"/etc/config/value", false, true}, {"/etc/config/value", true, false},
		{"/dev", false, false}, {"/proc", false, false}, {"/proc/self/fd", false, false}, {"/proc/1/fd", false, false},
	} {
		if got := (&Policy{DenyRead: []string{tc.path}}).ValidateMasks(tc.writable, "/project", []string{"/cache"}); (got == nil) != tc.ok {
			t.Errorf("%s writable=%t: %v", tc.path, tc.writable, got)
		}
	}
}

func TestCanonicalDomainSuffixAndResourceLimits(t *testing.T) {
	for name, valid := range map[string]bool{
		"api.example.org": true, "x.xn--p1ai": true, "unit.test.": true,
		"127.1": false, "0177.0.0.1": false, "0x08.0x08.0x08.0x08": false, "x.xn--0": false,
	} {
		if _, err := Domain(name); (err == nil) != valid {
			t.Errorf("Domain(%q): %v", name, err)
		}
	}
	atLimit := Policy{Version: 1, CPUs: 32, MemoryMiB: 131072, DiskGiB: 1024, PidsMax: 65536}
	if err := atLimit.Normalize(); err != nil {
		t.Fatal(err)
	}
	for _, bump := range []func(*Policy){
		func(p *Policy) { p.CPUs++ }, func(p *Policy) { p.MemoryMiB++ },
		func(p *Policy) { p.DiskGiB++ }, func(p *Policy) { p.PidsMax++ },
	} {
		p := atLimit
		bump(&p)
		if p.Normalize() == nil {
			t.Fatalf("accepted excessive policy %+v", p)
		}
	}
}

func TestPreviewPortCeiling(t *testing.T) {
	ceiling := &Policy{Version: 1, AllowPreviewPorts: []int{443, 8080}}
	for _, tc := range []struct {
		request *Policy
		want    bool
	}{
		{nil, false}, {&Policy{Version: 1}, false}, {&Policy{Version: 1, AllowPreviewPorts: []int{9090, 8080, 8080}}, true},
	} {
		got, err := Restrict(tc.request, ceiling)
		if err != nil || got.PermitsPreview(8080) != tc.want || got.PermitsPreview(9090) || got.PermitsPreview(443) || (tc.want && len(got.AllowPreviewPorts) != 1) {
			t.Fatalf("unexpected effective preview ports: %+v %v", got, err)
		}
	}
	for _, port := range []int{-1, 0, 3128, 65536} {
		p := &Policy{Version: 1, AllowPreviewPorts: []int{port}}
		if p.Normalize() == nil || p.PermitsPreview(port) {
			t.Fatal(port)
		}
	}
}
