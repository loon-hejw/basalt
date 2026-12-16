// Package microvm owns VM lifecycle and remote disks on a trusted Linux node.
package microvm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hejw/basalt/internal/snapshot"
)

const ConfigPath = "/etc/basalt-sandbox/config.json"

type Profile struct {
	WorkspaceStorage *snapshot.Profile `json:"workspace_storage,omitempty"`
	Kind             string            `json:"kind"`
	Mount            string            `json:"mount"`
	ProtectedHosts   []string          `json:"protected_hosts"`
}

type VMPaths struct {
	JailBase    string
	Firecracker string
	Jailer      string
}

type Config struct {
	MemoryBackend string  `json:"memory_backend,omitempty"`
	VM            VMPaths `json:"-"`
	launch        func(string, string, int, ...string) error

	CacheRoot         string             `json:"cache_root,omitempty"`
	Kernel            string             `json:"kernel"`
	Template          string             `json:"template"`
	GuestWritableRoot bool               `json:"guest_writable_root,omitempty"`
	GuestConsole      string             `json:"guest_console,omitempty"`
	GuestInit         bool               `json:"guest_init,omitempty"`
	TemplateVersion   string             `json:"template_version"`
	HostTools         string             `json:"host_tools,omitempty"`
	Profiles          map[string]Profile `json:"profiles"`
	Deny              []netip.Prefix     `json:"deny_cidrs"`
}

func LoadConfigAt(path string, launch func(string, string, int, ...string) error) (Config, error) {
	c := Config{VM: VMPaths{JailBase: defaultJailBase, Firecracker: "/usr/local/bin/firecracker", Jailer: "/usr/local/bin/jailer"}, launch: launch}
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	if !filepath.IsAbs(c.Kernel) || !filepath.IsAbs(c.Template) || c.TemplateVersion == "" || len(c.Profiles) == 0 {
		return c, errors.New("incomplete sandbox configuration")
	}
	if c.MemoryBackend != "" && c.MemoryBackend != "File" && c.MemoryBackend != "Uffd" {
		return c, errors.New("memory_backend must be File or Uffd")
	}
	switch c.GuestConsole {
	case "", "ttyS0", "ttyAMA0", "hvc0":
	default:
		return c, errors.New("unsupported guest_console")
	}
	if c.CacheRoot == "" {
		c.CacheRoot = "/var/lib/basalt/dependency-caches"
	}
	if !filepath.IsAbs(c.CacheRoot) {
		return c, errors.New("cache_root must be absolute")
	}
	if c.HostTools != "" && !filepath.IsAbs(c.HostTools) {
		return c, errors.New("host_tools must be an absolute path")
	}
	for name, p := range c.Profiles {
		if p.WorkspaceStorage != nil {
			if err := p.WorkspaceStorage.Validate(); err != nil {
				return c, fmt.Errorf("workspace storage %s: %w", name, err)
			}
		}
		if name == "" || !filepath.IsAbs(p.Mount) || filepath.Clean(p.Mount) != p.Mount || (p.Kind != "nfs" && p.Kind != "s3") {
			return c, fmt.Errorf("invalid storage profile %q", name)
		}
		if len(p.ProtectedHosts) == 0 {
			return c, fmt.Errorf("storage profile %q requires its protected service hosts", name)
		}
	}
	return c, nil
}

type Store struct {
	dir  *os.File
	path string
}

func (s *Store) Close() { s.dir.Close() }

func (s *Store) task(id string) string { return filepath.Join(s.path, id) }

func ConfiguredMount(info, id, mount, kind string) error {
	escape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
	for line := range strings.SplitSeq(info, "\n") {
		// mountinfo(5): ID, parent, device, root, mount point, options; then filesystem, source and super options.
		mountPart, fsPart, ok := strings.Cut(line, " - ")
		mountFields, fsFields := strings.Fields(mountPart), strings.Fields(fsPart)
		if !ok || len(mountFields) < 6 || len(fsFields) < 3 || mountFields[0] != id || escape.Replace(mountFields[4]) != mount {
			continue
		}
		fsType, superOptions := fsFields[0], fsFields[2]
		opts := strings.Split(mountFields[5]+","+superOptions, ",")
		if !slices.Contains(opts, "rw") || slices.Contains(opts, "ro") {
			return errors.New("storage is read-only")
		}
		if kind == "nfs" && (fsType == "nfs4" || (fsType == "nfs" && strings.Contains(superOptions, "vers=4"))) {
			for _, v := range opts {
				if v == "nolock" || v == "local_lock=all" || v == "local_lock=flock" {
					return errors.New("NFS requires distributed flock")
				}
			}
			return nil
		}
		if kind == "s3" && fsType == "fuse.juicefs" {
			return nil
		}
	}
	return fmt.Errorf("%s is not a mounted %s backend", mount, kind)
}

func (c Config) Open(name string) (*Store, error) {
	p, ok := c.Profiles[name]
	if !ok {
		return nil, fmt.Errorf("unknown storage profile %q", name)
	}
	f, err := os.Open(p.Mount)
	if err != nil {
		return nil, err
	}
	closeErr := func(err error) (*Store, error) { f.Close(); return nil, err }
	fdinfo, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", f.Fd()))
	if err != nil {
		return closeErr(err)
	}
	var mountID string
	for line := range strings.SplitSeq(string(fdinfo), "\n") {
		if v, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			mountID = strings.TrimSpace(v)
		}
	}
	info, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return closeErr(err)
	}
	if err = ConfiguredMount(string(info), mountID, p.Mount, p.Kind); err != nil {
		return closeErr(err)
	}
	// Pin the verified mount while helpers and the supervisor access it. Using
	// /proc/<pid> also lets trusted child utilities open it after exec.
	store := &Store{f, fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), f.Fd())}
	if p.Kind == "s3" {
		cfg, err := os.Open(filepath.Join(store.path, ".config"))
		if err != nil {
			return closeErr(err)
		}
		defer cfg.Close()
		var effective struct {
			Format struct{ Storage string }
			Chunk  struct{ Writeback *bool }
		}
		if err = json.NewDecoder(io.LimitReader(cfg, 1<<20)).Decode(&effective); err != nil {
			return closeErr(fmt.Errorf("read effective JuiceFS settings: %w", err))
		}
		if (effective.Format.Storage != "s3" && effective.Format.Storage != "minio") || effective.Chunk.Writeback == nil || *effective.Chunk.Writeback {
			return closeErr(errors.New("expected S3-backed JuiceFS with client writeback disabled"))
		}
	}
	return store, nil
}
