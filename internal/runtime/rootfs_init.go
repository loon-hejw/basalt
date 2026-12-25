package runtime

import (
	"strings"

	"github.com/hejw/basalt/internal/core/safefs"
)

var standardDevNodes = safefs.StandardDevNodes
var devSymlinks = safefs.DevSymlinks

const cgroup2Dir = "/sys/fs/cgroup"

func cgroup2Mounted(procMounts string) bool {
	for _, line := range strings.Split(procMounts, "\n") {
		if f := strings.Fields(line); len(f) >= 3 && f[1] == cgroup2Dir && f[2] == "cgroup2" {
			return true
		}
	}
	return false
}
