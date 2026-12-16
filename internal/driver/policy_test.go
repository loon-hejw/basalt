package driver

import (
	"testing"

	"github.com/hejw/basalt/internal/policy"
)

func TestWorkspaceGuestValidatesWritableRootMasks(t *testing.T) {
	for _, tc := range []struct {
		path     string
		accepted bool
	}{
		{"/var/tmp/secret", true}, {"/var/tmp/sub/secret", false}, {"/etc/custom/secret", false},
	} {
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
