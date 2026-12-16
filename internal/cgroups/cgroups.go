package cgroups

import "path/filepath"

// DefaultPidsMax counts both processes and threads in a workload.
const DefaultPidsMax = 512

// defaultRoot is the parent cgroup under which per-container cgroups live.
const defaultRoot = "/sys/fs/cgroup/basalt"

// Cgroup is a single container's cgroup v2 directory.
type Cgroup struct {
	root string
	id   string
}

// path returns the cgroup directory, e.g. /sys/fs/cgroup/basalt/<id>.
func (c *Cgroup) path() string {
	return filepath.Join(c.root, c.id)
}

// file returns the path of a control file inside the cgroup.
func (c *Cgroup) file(name string) string {
	return filepath.Join(c.path(), name)
}
