// Package cdi parses and validates Container Device Interface (CDI v0.6-v0.8) JSON specifications.
package cdi

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/hejw/basalt/internal/core/storage"
)

var (
	DefaultSpecDirs = []string{"/etc/cdi", "/var/run/cdi"}
	segmentRe       = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?$`)
	nameRe          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)
)

type Spec struct {
	Version        string         `json:"cdiVersion"`
	Kind           string         `json:"kind"`
	Devices        []Device       `json:"devices"`
	ContainerEdits ContainerEdits `json:"containerEdits,omitempty"`
}

type Device struct {
	Name           string         `json:"name"`
	ContainerEdits ContainerEdits `json:"containerEdits,omitempty"`
}

type ContainerEdits struct {
	Env         []string          `json:"env,omitempty"`
	DeviceNodes []DeviceNode      `json:"deviceNodes,omitempty"`
	Mounts      []Mount           `json:"mounts,omitempty"`
	Hooks       []json.RawMessage `json:"hooks,omitempty"`
}

type DeviceNode struct {
	Path        string `json:"path"`
	HostPath    string `json:"hostPath,omitempty"`
	Type        string `json:"type,omitempty"`
	Major       *int64 `json:"major,omitempty"`
	Minor       *int64 `json:"minor,omitempty"`
	FileMode    *int64 `json:"fileMode,omitempty"`
	Permissions string `json:"permissions,omitempty"`
	UID         *int64 `json:"uid,omitempty"`
	GID         *int64 `json:"gid,omitempty"`
}

type Mount struct {
	HostPath      string   `json:"hostPath"`
	ContainerPath string   `json:"containerPath"`
	Type          string   `json:"type,omitempty"`
	Options       []string `json:"options,omitempty"`
}

func ValidDeviceID(id string) bool {
	kind, name, ok := strings.Cut(id, "=")
	return ok && nameRe.MatchString(name) && !strings.Contains(name, "..") && validKind(kind)
}

func validKind(kind string) bool {
	vendor, class, ok := strings.Cut(kind, "/")
	return ok && !strings.Contains(class, "/") && segmentRe.MatchString(vendor) && segmentRe.MatchString(class)
}

func cleanAbsPath(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p && !strings.ContainsRune(p, 0) && !strings.Contains(p, "..")
}

func validateEdits(e ContainerEdits) error {
	if len(e.Hooks) > 0 {
		return errors.New("CDI hooks are not permitted in non-privileged sandboxes")
	}
	for _, env := range e.Env {
		if !strings.Contains(env, "=") || strings.ContainsRune(env, 0) {
			return fmt.Errorf("invalid CDI env entry %q", env)
		}
	}
	for _, d := range e.DeviceNodes {
		if !cleanAbsPath(d.Path) || !strings.HasPrefix(d.Path, "/dev/") {
			return fmt.Errorf("CDI device node must be under /dev/: %q", d.Path)
		}
		if d.HostPath != "" && (!cleanAbsPath(d.HostPath) || !strings.HasPrefix(d.HostPath, "/dev/")) {
			return fmt.Errorf("CDI host device path must be under /dev/: %q", d.HostPath)
		}
		if d.Type != "" && d.Type != "c" && d.Type != "b" {
			return fmt.Errorf("unsupported CDI device node type %q", d.Type)
		}
		if strings.Trim(d.Permissions, "rwm") != "" {
			return fmt.Errorf("invalid CDI device permissions %q", d.Permissions)
		}
	}
	for _, m := range e.Mounts {
		if !cleanAbsPath(m.HostPath) || !cleanAbsPath(m.ContainerPath) || m.ContainerPath == "/" {
			return fmt.Errorf("invalid CDI mount paths %q -> %q", m.HostPath, m.ContainerPath)
		}
		if slices.Contains(m.Options, "rw") || slices.Contains(m.Options, "dev") || slices.Contains(m.Options, "suid") {
			return fmt.Errorf("CDI mount %q contains disallowed mount option", m.ContainerPath)
		}
		if !slices.Contains(m.Options, "ro") {
			return fmt.Errorf("CDI mount %q must be read-only (ro)", m.ContainerPath)
		}
	}
	return nil
}

type Registry struct {
	specs   map[string]Spec
	devices map[string]ContainerEdits
}

func Load(dirs ...string) (*Registry, error) {
	if len(dirs) == 0 {
		dirs = DefaultSpecDirs
	}
	r := &Registry{specs: map[string]Spec{}, devices: map[string]ContainerEdits{}}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			var spec Spec
			if err := storage.ReadJSON(filepath.Join(dir, entry.Name()), &spec); err != nil {
				return nil, fmt.Errorf("parse CDI spec %s: %w", entry.Name(), err)
			}
			if err := r.Add(spec); err != nil {
				return nil, fmt.Errorf("invalid CDI spec %s: %w", entry.Name(), err)
			}
		}
	}
	return r, nil
}

func (r *Registry) Add(spec Spec) error {
	if !strings.HasPrefix(spec.Version, "0.6.") && !strings.HasPrefix(spec.Version, "0.7.") && !strings.HasPrefix(spec.Version, "0.8.") {
		return fmt.Errorf("unsupported cdiVersion %q", spec.Version)
	}
	if !validKind(spec.Kind) {
		return fmt.Errorf("invalid CDI kind %q", spec.Kind)
	}
	if err := validateEdits(spec.ContainerEdits); err != nil {
		return err
	}
	if _, dup := r.specs[spec.Kind]; dup {
		return fmt.Errorf("duplicate CDI spec kind %q", spec.Kind)
	}
	r.specs[spec.Kind] = spec
	for _, dev := range spec.Devices {
		id := spec.Kind + "=" + dev.Name
		if !ValidDeviceID(id) {
			return fmt.Errorf("invalid CDI device ID %q", id)
		}
		if err := validateEdits(dev.ContainerEdits); err != nil {
			return fmt.Errorf("device %s: %w", id, err)
		}
		if _, dup := r.devices[id]; dup {
			return fmt.Errorf("duplicate CDI device %q", id)
		}
		r.devices[id] = dev.ContainerEdits
	}
	return nil
}

func (e *ContainerEdits) appendFrom(src ContainerEdits) {
	e.Env = append(e.Env, src.Env...)
	e.DeviceNodes = append(e.DeviceNodes, src.DeviceNodes...)
	e.Mounts = append(e.Mounts, src.Mounts...)
}

func (r *Registry) Resolve(deviceIDs []string) (ContainerEdits, error) {
	var merged ContainerEdits
	seenKind, seenDev := map[string]bool{}, map[string]bool{}
	for _, id := range deviceIDs {
		if !ValidDeviceID(id) {
			return ContainerEdits{}, fmt.Errorf("invalid CDI device ID %q", id)
		}
		if seenDev[id] {
			continue
		}
		seenDev[id] = true
		devEdits, ok := r.devices[id]
		if !ok {
			return ContainerEdits{}, fmt.Errorf("unknown CDI device %q", id)
		}
		if kind, _, _ := strings.Cut(id, "="); !seenKind[kind] {
			seenKind[kind] = true
			merged.appendFrom(r.specs[kind].ContainerEdits)
		}
		merged.appendFrom(devEdits)
	}
	return merged, nil
}

func (r *Registry) GPUCount() int {
	n := 0
	for id := range r.devices {
		if kind, _, _ := strings.Cut(id, "="); strings.HasSuffix(kind, "/gpu") {
			n++
		}
	}
	return n
}
