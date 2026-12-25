// Package ocispec maps the supported Linux OCI runtime bundle to a basalt workload.
package ocispec

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/policy"
)

type Process struct {
	Args                         []string            `json:"args"`
	Env                          []string            `json:"env"`
	Cwd                          string              `json:"cwd"`
	Capabilities                 map[string][]string `json:"capabilities"`
	ApparmorProfile string              `json:"apparmorProfile"`
	SelinuxLabel    string              `json:"selinuxLabel"`
}
type Root struct {
	Path     string `json:"path"`
	Readonly bool   `json:"readonly"`
}
type Mount struct {
	Destination, Type, Source string
	Options                   []string
	UIDMappings               []Mapping `json:"uidMappings"`
	GIDMappings               []Mapping `json:"gidMappings"`
}
type Namespace struct{ Type, Path string }
type Mapping struct{ ContainerID, HostID, Size uint32 }
type Device struct {
	Path, Type   string
	Major, Minor int64
}
type Access struct {
	Allow        bool
	Type         string
	Major, Minor *int64
	Access       string
}
type Linux struct {
	Namespaces                     []Namespace
	UIDMappings, GIDMappings       []Mapping
	MaskedPaths, ReadonlyPaths     []string
	RootfsPropagation, CgroupsPath string
	Devices                        []Device
	Resources                      struct {
		CPU struct {
			Quota  *int64
			Period *uint64
		}
		Memory  struct{ Limit *int64 }
		Pids    struct{ Limit int }
		Devices []Access
		Unified map[string]string
	}
	Seccomp                json.RawMessage
	Sysctl                 map[string]string
	MountLabel             string          `json:"mountLabel"`
	IntelRdt    json.RawMessage `json:"intelRdt"`
	Personality json.RawMessage `json:"personality"`
}
type Bundle struct {
	Version     string `json:"ociVersion"`
	Root        Root
	Process     Process
	Mounts      []Mount
	Linux       *Linux
	Hostname    string
	Hooks       map[string][]json.RawMessage
	Annotations map[string]string
}

func absolute(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p && !strings.ContainsRune(p, 0)
}

var procNSPath = regexp.MustCompile(`^/proc/[1-9][0-9]*/ns/(net|ipc|uts|user)$`)

func allowedNSJoin(nsType, nsPath string) bool {
	if !absolute(nsPath) {
		return false
	}
	if nsType == "network" && (within(nsPath, "/run/netns") || within(nsPath, "/var/run/netns")) {
		return true
	}
	m := procNSPath.FindStringSubmatch(nsPath)
	want := map[string]string{"network": "net", "ipc": "ipc", "uts": "uts", "user": "user"}[nsType]
	return m != nil && want != "" && m[1] == want
}

func within(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

func allowedBindSource(src, bundle string) bool {
	if !absolute(src) {
		return false
	}
	return slices.ContainsFunc([]string{
		filepath.Join(bundle, "volumes"),
		"/var/lib/kubelet/pods",
		"/var/lib/rancher/k3s/agent/kubelet/pods",
		"/var/lib/containerd/io.containerd.grpc.v1.cri/sandboxes",
		"/run/containerd/io.containerd.grpc.v1.cri/sandboxes",
		"/run/k3s/containerd/io.containerd.grpc.v1.cri/sandboxes",
		"/var/lib/rancher/rke2/agent/containerd/io.containerd.grpc.v1.cri/sandboxes",
	}, func(root string) bool { return within(src, root) })
}

func delegated(m []Mapping) bool {
	return len(m) > 0 && !slices.ContainsFunc(m, func(x Mapping) bool {
		return x.Size == 0 || x.HostID < 65536 || uint64(x.HostID)+uint64(x.Size) > 1<<32
	})
}

func allowedDevice(d Device) bool {
	return slices.ContainsFunc(safefs.StandardDevNodes, func(n safefs.DevNode) bool {
		return d.Path == n.Path && d.Type == "c" && d.Major == int64(n.Major) && d.Minor == int64(n.Minor)
	})
}

func readBundle(dir string) (*Bundle, []byte, error) {
	bundle, err := filepath.EvalSymlinks(dir)
	if err == nil {
		bundle, err = filepath.Abs(bundle)
	}
	if err != nil {
		return nil, nil, err
	}
	f, err := os.OpenRoot(bundle)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	data, err := f.Open("config.json")
	if err != nil {
		return nil, nil, err
	}
	defer data.Close()
	raw, err := safefs.ReadLimited(data, 4<<20)
	if err != nil {
		if strings.HasPrefix(err.Error(), "data exceeds ") {
			return nil, nil, errors.New("OCI config too large")
		}
		return nil, nil, err
	}
	var b Bundle
	if err = json.Unmarshal(raw, &b); err != nil {
		return nil, nil, err
	}
	return &b, raw, b.validate(bundle)
}

func Read(dir string) (*Bundle, driver.Spec, error) {
	var s driver.Spec
	b, _, err := readBundle(dir)
	if err != nil {
		return nil, s, err
	}
	p := &policy.Policy{Version: 1, DenyRead: slices.Clone(b.Linux.MaskedPaths), PidsMax: b.Linux.Resources.Pids.Limit}
	if cpu := b.Linux.Resources.CPU; cpu.Quota != nil && *cpu.Quota > 0 {
		period := uint64(100000)
		if cpu.Period != nil {
			period = *cpu.Period
		}
		if period == 0 {
			return nil, s, errors.New("zero OCI CPU period")
		}
		p.CPUs = float64(*cpu.Quota) / float64(period)
	}
	if n := b.Linux.Resources.Memory.Limit; n != nil && *n > 0 {
		p.MemoryMiB = int((*n-1)/(1<<20) + 1)
	}
	return b, driver.Spec{Driver: driver.Container, Mode: driver.ModeService, Args: slices.Clone(b.Process.Args), Env: slices.Clone(b.Process.Env), WorkingDir: b.Process.Cwd, CPUs: p.CPUs, MemoryMiB: p.MemoryMiB, Policy: p}, nil
}

func (b *Bundle) validate(bundle string) error {
	if v := strings.Split(b.Version, "."); len(v) != 3 || v[0] != "1" || (v[1] != "1" && v[1] != "2") {
		return fmt.Errorf("unsupported OCI version %q", b.Version)
	}
	if b.Linux == nil || len(b.Process.Args) == 0 || !absolute(b.Process.Cwd) {
		return errors.New("expected a Linux OCI bundle, argv and absolute cwd")
	}
	for _, hooks := range b.Hooks {
		if len(hooks) > 0 {
			return errors.New("OCI host hooks are unsupported")
		}
	}
	root := b.Root.Path
	if !filepath.IsAbs(root) {
		if !filepath.IsLocal(root) {
			return errors.New("invalid OCI root")
		}
		root = filepath.Join(bundle, root)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	if !within(root, bundle) || root == bundle {
		return errors.New("OCI root must be a directory inside its bundle")
	}
	if info, e := os.Stat(root); e != nil || !info.IsDir() {
		return errors.New("OCI root is not a directory")
	}
	b.Root.Path = root
	allowedCaps := []string{"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FOWNER", "CAP_FSETID", "CAP_KILL", "CAP_SETGID", "CAP_SETUID", "CAP_SETPCAP", "CAP_NET_BIND_SERVICE", "CAP_SYS_CHROOT", "CAP_AUDIT_WRITE", "CAP_SETFCAP", "CAP_NET_RAW", "CAP_MKNOD"}
	for _, set := range b.Process.Capabilities {
		for _, cap := range set {
			if !slices.Contains(allowedCaps, cap) {
				return fmt.Errorf("unsupported OCI capability %s", cap)
			}
		}
	}
	if b.Process.ApparmorProfile != "" || b.Process.SelinuxLabel != "" {
		return errors.New("custom OCI security labels are not supported")
	}
	l := b.Linux
	if l.MountLabel != "" || (len(l.IntelRdt) > 0 && string(l.IntelRdt) != "null") || (len(l.Personality) > 0 && string(l.Personality) != "null") {
		return errors.New("unsupported OCI linux security overrides")
	}
	if l.RootfsPropagation != "" && l.RootfsPropagation != "private" && l.RootfsPropagation != "rprivate" {
		return errors.New("OCI root propagation must be private")
	}
	seen := map[string]bool{}
	for _, ns := range l.Namespaces {
		if !slices.Contains([]string{"pid", "ipc", "uts", "mount", "network", "user", "cgroup"}, ns.Type) || seen[ns.Type] {
			return fmt.Errorf("invalid OCI namespace %q", ns.Type)
		}
		seen[ns.Type] = true
		if ns.Path != "" && !allowedNSJoin(ns.Type, ns.Path) {
			return fmt.Errorf("unsupported namespace join %q", ns.Path)
		}
	}
	for _, name := range []string{"mount", "pid", "ipc", "uts", "network", "user"} {
		if !seen[name] {
			return fmt.Errorf("OCI sandbox requires a private %s namespace", name)
		}
	}
	if !delegated(l.UIDMappings) || !delegated(l.GIDMappings) {
		return errors.New("OCI sandbox requires subordinate UID and GID mappings")
	}
	sysDest := map[string]string{"proc": "/proc", "sysfs": "/sys", "devpts": "/dev/pts", "mqueue": "/dev/mqueue", "cgroup": "/sys/fs/cgroup", "cgroup2": "/sys/fs/cgroup"}
	for _, m := range b.Mounts {
		if len(m.UIDMappings) > 0 || len(m.GIDMappings) > 0 {
			return errors.New("custom OCI mount ID mappings are not supported")
		}
		if !absolute(m.Destination) || m.Destination == "/" {
			return errors.New("invalid OCI mount destination")
		}
		for _, o := range m.Options {
			if slices.Contains([]string{"shared", "rshared", "slave", "rslave", "dev", "suid"}, o) {
				return fmt.Errorf("unsupported OCI mount option %s", o)
			}
		}
		switch m.Type {
		case "proc", "sysfs", "devpts", "mqueue", "cgroup", "cgroup2":
			if m.Destination != sysDest[m.Type] {
				return fmt.Errorf("unsupported destination for %s", m.Type)
			}
			if (m.Type == "sysfs" || strings.HasPrefix(m.Type, "cgroup")) && !slices.Contains(m.Options, "ro") {
				return errors.New("system mounts must be read-only")
			}
		case "tmpfs":
		case "bind", "none":
			if !slices.Contains(m.Options, "bind") && !slices.Contains(m.Options, "rbind") {
				return errors.New("expected bind mount")
			}
			src, err := filepath.EvalSymlinks(m.Source)
			if err != nil {
				return err
			}
			if !allowedBindSource(src, bundle) {
				return fmt.Errorf("unsupported OCI bind source %q", m.Source)
			}
		default:
			return fmt.Errorf("unsupported OCI filesystem %q", m.Type)
		}
	}
	for _, d := range l.Devices {
		if !allowedDevice(d) {
			return fmt.Errorf("unsupported OCI device %s", d.Path)
		}
	}
	for _, a := range l.Resources.Devices {
		if !a.Allow {
			continue
		}
		if a.Type != "c" || a.Major == nil || a.Minor == nil {
			return errors.New("unbounded OCI device access")
		}
		if !slices.ContainsFunc(safefs.StandardDevNodes, func(n safefs.DevNode) bool {
			return allowedDevice(Device{n.Path, "c", *a.Major, *a.Minor})
		}) {
			return errors.New("unsupported OCI device access")
		}
	}
	for _, p := range append(slices.Clone(l.MaskedPaths), l.ReadonlyPaths...) {
		if !absolute(p) || p == "/" {
			return errors.New("invalid OCI restricted path")
		}
	}
	if len(l.Resources.Unified) > 0 || len(l.Sysctl) > 0 {
		return errors.New("unsupported unified cgroup or sysctl override")
	}
	return nil
}
