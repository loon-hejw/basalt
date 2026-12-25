// Package cgroups manages Linux cgroup v2 resource limits for containers.
package cgroups

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	DefaultPidsMax = 512
	defaultRoot    = "/sys/fs/cgroup/basalt"
	cpuPeriod      = 100000
)

type Cgroup struct{ root, id string }

func (c *Cgroup) path() string            { return filepath.Join(c.root, c.id) }
func (c *Cgroup) file(name string) string { return filepath.Join(c.path(), name) }

func parseMemory(s string) (int64, error) {
	if s == "" {
		return 0, fmt.Errorf("empty memory value")
	}
	mult, num := int64(1), s
	switch s[len(s)-1] {
	case 'k', 'K':
		mult, num = 1<<10, s[:len(s)-1]
	case 'm', 'M':
		mult, num = 1<<20, s[:len(s)-1]
	case 'g', 'G':
		mult, num = 1<<30, s[:len(s)-1]
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64/mult {
		return 0, fmt.Errorf("invalid memory value %q", s)
	}
	return n * mult, nil
}

func parseCPU(s string) (string, error) {
	cpus, err := cpuCount(s)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d %d", int64(cpus*cpuPeriod), cpuPeriod), nil
}

func SandboxLimits(cpu, memory string) (float64, int, error) {
	var cpus float64
	var bytes int64
	var err error
	if cpu != "" {
		if cpus, err = cpuCount(cpu); err != nil {
			return 0, 0, err
		}
	}
	if memory != "" {
		if bytes, err = parseMemory(memory); err != nil {
			return 0, 0, err
		}
		if bytes%(1<<20) != 0 {
			return 0, 0, fmt.Errorf("sandbox memory must be a whole number of MiB")
		}
	}
	return cpus, int(bytes >> 20), nil
}

func cpuCount(s string) (float64, error) {
	if s == "" {
		return 0, fmt.Errorf("empty cpu value")
	}
	num, pct := strings.CutSuffix(s, "%")
	cpus, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid cpu value %q: %w", s, err)
	}
	if pct {
		cpus /= 100
	}
	value := cpus * float64(cpuPeriod)
	if cpus <= 0 || math.IsNaN(value) || math.IsInf(value, 0) || value >= float64(math.MaxInt64) || value < 1 {
		return 0, fmt.Errorf("unrepresentable cpu quota %q", s)
	}
	return cpus, nil
}
