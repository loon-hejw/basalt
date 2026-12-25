package cgroups

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

func New(id string) (*Cgroup, error) { return NewAt(ResolveRoot(), id) }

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

func FromID(id string) *Cgroup { return &Cgroup{root: ResolveRoot(), id: id} }

func (c *Cgroup) enableController(name string) error {
	subtree := filepath.Join(c.root, "cgroup.subtree_control")
	if err := os.WriteFile(subtree, []byte("+"+name), 0644); err != nil {
		return fmt.Errorf("enable controllers in %s: %w", subtree, err)
	}
	return nil
}

func (c *Cgroup) writeLimit(controller, file, value string) error {
	if err := c.enableController(controller); err != nil {
		return err
	}
	if err := os.WriteFile(c.file(file), []byte(value), 0644); err != nil {
		return fmt.Errorf("write %s: %w", file, err)
	}
	return nil
}

func (c *Cgroup) SetPids(n int) error { return c.writeLimit("pids", "pids.max", strconv.Itoa(n)) }

func (c *Cgroup) SetMemory(value string) error {
	bytes, err := parseMemory(value)
	if err != nil {
		return err
	}
	return c.writeLimit("memory", "memory.max", strconv.FormatInt(bytes, 10))
}

func (c *Cgroup) SetCPU(value string) error {
	maxv, err := parseCPU(value)
	if err != nil {
		return err
	}
	return c.writeLimit("cpu", "cpu.max", maxv)
}

func (c *Cgroup) AddProcess(pid int) error {
	if err := os.WriteFile(c.file("cgroup.procs"), []byte(strconv.Itoa(pid)), 0644); err != nil {
		return fmt.Errorf("add pid %d to cgroup: %w", pid, err)
	}
	return nil
}

func (c *Cgroup) Delete() error {
	if err := os.Remove(c.path()); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove cgroup %s: %w", c.path(), err)
	}
	return nil
}

func (c *Cgroup) Open() (*os.File, error) { return os.Open(c.path()) }

func (c *Cgroup) ApplyLimits(pids int, memory, cpu string) error {
	if pids > 0 {
		if err := c.SetPids(pids); err != nil {
			return err
		}
	}
	if memory != "" {
		if err := c.SetMemory(memory); err != nil {
			return err
		}
	}
	if cpu != "" {
		if err := c.SetCPU(cpu); err != nil {
			return err
		}
	}
	return nil
}

func ResolveRoot() string {
	if p := os.Getenv("BASALT_CGROUP_ROOT"); filepath.IsAbs(p) {
		return p
	}
	return defaultRoot
}
