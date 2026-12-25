package driver

import (
	"math"
	"testing"

	"github.com/hejw/basalt/internal/policy"
)

func TestWorkloadDefaultsAndValidation(t *testing.T) {
	for mode, want := range map[Mode]NetworkPolicy{ModeSession: NetNone, ModeJob: NetNone, ModeService: NetBridge} {
		if got := (Spec{Mode: mode}).WithDefaults().Network; got != want {
			t.Errorf("%s default %s, want %s", mode, got, want)
		}
		if got := (Spec{Mode: mode, Network: NetEgress}).WithDefaults().Network; got != NetEgress {
			t.Errorf("lost explicit egress in %s", mode)
		}
	}
	caps := Capabilities{Modes: []Mode{ModeJob}, Networks: []NetworkPolicy{NetNone}}
	for _, c := range []struct {
		name, dir string
		cpu       float64
		valid     bool
	}{
		{Container, "/build", .5, true}, {MicroVM, "", .5, false}, {Native, "/workspace/sub", 1, true}, {Native, "/build", 1, false}, {Container, "", math.NaN(), false},
	} {
		if err := Validate(c.name, caps, Spec{Mode: ModeJob, Args: []string{"pwd"}, CPUs: c.cpu, WorkingDir: c.dir}); (err == nil) != c.valid {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func TestWorkspaceGuestValidatesWritableRootMasks(t *testing.T) {
	for _, tc := range []struct {
		path     string
		accepted bool
	}{{"/var/tmp/secret", true}, {"/var/tmp/sub/secret", false}, {"/etc/custom/secret", false}} {
		s := Spec{Driver: MicroVM, Mode: ModeSession, Policy: &policy.Policy{Version: 1, DenyRead: []string{tc.path}}}
		if err := ApplyPolicy(&s); (err == nil) != tc.accepted {
			t.Errorf("%s: %v", tc.path, err)
		}
		s.Driver = ""
		if err := Validate(MicroVM, Capabilities{Modes: []Mode{ModeSession}, Networks: []NetworkPolicy{NetNone}}, s); (err == nil) != tc.accepted {
			t.Errorf("implicitly selected microVM with %s: %v", tc.path, err)
		}
	}
}
