package cgroups

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// New creates a cgroup directory for the given container id under the default
// root. It requires cgroup v2 and root privileges.
//
// Each requested controller is delegated when its limit is configured.
func New(id string) (*Cgroup, error) {
	return NewAt(configuredRoot(), id)
}

func NewAt(root, id string) (*Cgroup, error) {
	c := &Cgroup{root: root, id: id}
	if err := os.MkdirAll(c.root, 0755); err != nil {
		return nil, fmt.Errorf("create cgroup root %s: %w", c.root, err)
	}
	if err := os.MkdirAll(c.path(), 0755); err != nil {
		return nil, fmt.Errorf("create cgroup %s: %w", c.path(), err)
	}
	return c, nil
}

// FromID returns a Cgroup handle for an existing container id without creating
// any directory. Use it for teardown (Delete) of a previously created cgroup.
func FromID(id string) *Cgroup {
	return &Cgroup{root: configuredRoot(), id: id}
}

func (c *Cgroup) enableController(name string) error {
	subtree := filepath.Join(c.root, "cgroup.subtree_control")
	if err := os.WriteFile(subtree, []byte("+"+name), 0644); err != nil {
		return fmt.Errorf("enable controllers in %s: %w", subtree, err)
	}
	return nil
}

// SetPids limits threads and processes in the entire task cgroup.
func (c *Cgroup) SetPids(n int) error {
	if err := c.enableController("pids"); err != nil {
		return err
	}
	return os.WriteFile(c.file("pids.max"), []byte(strconv.Itoa(n)), 0644)
}

func (c *Cgroup) SetMemory(value string) error {
	bytes, err := parseMemory(value)
	if err != nil {
		return err
	}
	if err := c.enableController("memory"); err != nil {
		return err
	}
	if err := os.WriteFile(c.file("memory.max"), []byte(strconv.FormatInt(bytes, 10)), 0644); err != nil {
		return fmt.Errorf("write memory.max: %w", err)
	}
	return nil
}

// SetCPU sets cpu.max from a CPU limit like "0.5" or "50%".
func (c *Cgroup) SetCPU(value string) error {
	maxv, err := parseCPU(value)
	if err != nil {
		return err
	}
	if err := c.enableController("cpu"); err != nil {
		return err
	}
	if err := os.WriteFile(c.file("cpu.max"), []byte(maxv), 0644); err != nil {
		return fmt.Errorf("write cpu.max: %w", err)
	}
	return nil
}

// AddProcess moves the process with the given pid into this cgroup by writing
// to cgroup.procs.
func (c *Cgroup) AddProcess(pid int) error {
	if err := os.WriteFile(c.file("cgroup.procs"), []byte(strconv.Itoa(pid)), 0644); err != nil {
		return fmt.Errorf("add pid %d to cgroup: %w", pid, err)
	}
	return nil
}

// Delete removes the cgroup directory. Safe to call during cleanup; the cgroup
// must have no member processes (the container process has exited by then).
func (c *Cgroup) Delete() error {
	if err := os.Remove(c.path()); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove cgroup %s: %w", c.path(), err)
	}
	return nil
}

func (c *Cgroup) Open() (*os.File, error) { return os.Open(c.path()) }

func configuredRoot() string {
	if p := os.Getenv("BASALT_CGROUP_ROOT"); filepath.IsAbs(p) {
		return p
	}
	return defaultRoot
}
