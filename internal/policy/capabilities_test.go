package policy

import (
	"reflect"
	"testing"
)

func TestNormalizeCapabilities(t *testing.T) {
	got, err := NormalizeCapabilities(nil)
	if err != nil || got != nil {
		t.Fatalf("empty input: got=%v err=%v", got, err)
	}

	got, err = NormalizeCapabilities([]string{"net_admin", "CAP_NET_RAW,net_bind_service", "NET_ADMIN", "setuid,setgid", "KILL"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{
		"CAP_KILL",
		"CAP_NET_ADMIN",
		"CAP_NET_BIND_SERVICE",
		"CAP_NET_RAW",
		"CAP_SETGID",
		"CAP_SETUID",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	for _, bad := range [][]string{
		{"ALL"},
		{"CAP_SYS_ADMIN"},
		{"SYS_PTRACE"},
		{"CAP_DAC_OVERRIDE"},
		{""},
		{"NET_ADMIN,"},
		{"NET_ADMIN,CAP_SYS_MODULE"},
	} {
		if _, err := NormalizeCapabilities(bad); err == nil {
			t.Errorf("expected error for %v", bad)
		}
	}
}
