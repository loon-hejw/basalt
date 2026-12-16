package cgroups

import "testing"

func TestCgroupPath(t *testing.T) {
	cg := &Cgroup{root: "/sys/fs/cgroup/basalt", id: "abc123"}
	if got := cg.path(); got != "/sys/fs/cgroup/basalt/abc123" {
		t.Errorf("path = %q", got)
	}
	if got := cg.file("memory.max"); got != "/sys/fs/cgroup/basalt/abc123/memory.max" {
		t.Errorf("file = %q", got)
	}
}
