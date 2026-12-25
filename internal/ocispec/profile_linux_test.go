//go:build linux

package ocispec

import (
	"encoding/json"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestValidateExecArgsRejectsBypass(t *testing.T) {
	rejected := [][]string{
		{"--privileged", "cid", "/bin/sh"},
		{"--cwd", "/tmp", "--privileged", "cid", "/bin/sh"},
		{"-u", "0", "--cap", "CAP_SYS_ADMIN", "cid", "/bin/sh"},
		{"--cwd", "/tmp", "-p", "/tmp/process.json", "cid"},
		{"--process=/tmp/process.json", "cid"},
		{"--no-new-privs=false", "cid", "/bin/sh"},
		{"--apparmor=unconfined", "cid", "/bin/sh"},
	}
	for _, args := range rejected {
		if _, _, _, err := ParseExecArgs(args); err == nil {
			t.Fatalf("expected error for exec args %v", args)
		}
	}
	allowed := [][]string{
		{"--cwd", "/tmp", "-e", "A=1", "cid", "/bin/echo", "--privileged"},
		{"-u", "1000:1000", "--", "cid", "/bin/sh", "-c", "echo -p"},
	}
	for _, args := range allowed {
		if _, _, _, err := ParseExecArgs(args); err != nil {
			t.Fatalf("unexpected error for exec args %v: %v", args, err)
		}
	}
}

func TestConfinedProfileAddsClone3ENOSYS(t *testing.T) {
	caller, _ := json.Marshal(map[string]any{
		"defaultAction": "SCMP_ACT_ERRNO",
		"syscalls": []map[string]any{
			{"names": []string{"read", "write", "exit_group"}, "action": "SCMP_ACT_ALLOW"},
		},
	})
	p, err := confinedProfile(caller)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range p.Syscalls {
		if r.Action == "SCMP_ACT_ERRNO" && slices.Contains(r.Names, "clone3") && r.Errno != nil && *r.Errno == uint(unix.ENOSYS) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected clone3 -> ENOSYS rule in intersected profile: %+v", p.Syscalls)
	}
}
