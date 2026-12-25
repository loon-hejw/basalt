// Package sandboxfile parses and validates declarative Sandboxfile manifests
// shared across local-first development and cluster/Kubernetes templates.
package sandboxfile

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/policy"
	"gopkg.in/yaml.v3"
)

const maxFileSize = 256 << 10

var (
	namePattern  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
	defaultNames = []string{"Sandboxfile", "Sandboxfile.yaml", "Sandboxfile.yml", "Sandboxfile.json"}
)

type Resources struct {
	CPUs          float64 `yaml:"cpus" json:"cpus,omitempty"`
	MemoryMiB     int     `yaml:"memory_mib" json:"memory_mib,omitempty"`
	DiskGiB       int     `yaml:"disk_gib" json:"disk_gib,omitempty"`
	HardDiskQuota bool    `yaml:"hard_disk_quota" json:"hard_disk_quota,omitempty"`
}

type File struct {
	Version             int                `yaml:"version" json:"version"`
	Name                string             `yaml:"name" json:"name"`
	Image               string             `yaml:"image" json:"image,omitempty"`
	Driver              string             `yaml:"driver" json:"driver,omitempty"`
	Storage             string             `yaml:"storage" json:"storage,omitempty"`
	Resources           Resources          `yaml:"resources" json:"resources,omitempty"`
	WorkingDir          string             `yaml:"working_dir" json:"working_dir,omitempty"`
	Env                 []string           `yaml:"env" json:"env,omitempty"`
	WritableRoot        bool               `yaml:"writable_root" json:"writable_root,omitempty"`
	AllowPackageInstall bool               `yaml:"allow_package_install" json:"allow_package_install,omitempty"`
	Packages            []string           `yaml:"packages" json:"packages,omitempty"`
	Policy              *policy.Policy     `yaml:"policy" json:"policy,omitempty"`
	CacheProject        string             `yaml:"cache_project" json:"cache_project,omitempty"`
	CacheMounts         []cachemount.Mount `yaml:"cache_mounts" json:"cache_mounts,omitempty"`
	ImageVolumes        []driver.ImageVolume `yaml:"image_volumes" json:"image_volumes,omitempty"`
	PreviewPorts        []int              `yaml:"preview_ports" json:"preview_ports,omitempty"`
	SnapshotMemory      bool               `yaml:"snapshot_memory" json:"snapshot_memory,omitempty"`
	TTLSeconds          int                `yaml:"ttl_seconds" json:"ttl_seconds,omitempty"`
}

// Parse decodes and strictly validates a YAML or JSON Sandboxfile.
func Parse(data []byte) (*File, error) {
	if len(data) == 0 || len(data) > maxFileSize {
		return nil, errors.New("Sandboxfile must be between 1 byte and 256 KiB")
	}
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("parse Sandboxfile: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("Sandboxfile must contain a single document")
	}
	return &f, f.Validate()
}

// Load reads a Sandboxfile from path (or searches standard filenames in cwd if path is empty).
func Load(path string) (*File, string, error) {
	if path == "" {
		for _, c := range defaultNames {
			if st, err := os.Stat(c); err == nil && st.Mode().IsRegular() {
				path = c
				break
			}
		}
		if path == "" {
			return nil, "", errors.New("no Sandboxfile found in current directory")
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, "", err
	}
	fh, err := os.Open(abs)
	if err != nil {
		return nil, "", err
	}
	defer fh.Close()
	if st, err := fh.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, "", errors.New("Sandboxfile must be a regular file up to 256 KiB")
	}
	raw, err := safefs.ReadLimited(fh, maxFileSize)
	if err != nil {
		return nil, "", err
	}
	f, err := Parse(raw)
	return f, abs, err
}

func (f *File) Validate() error {
	if f.Version != 1 {
		return fmt.Errorf("unsupported Sandboxfile version %d (expected 1)", f.Version)
	}
	if !namePattern.MatchString(f.Name) {
		return fmt.Errorf("invalid Sandboxfile name %q", f.Name)
	}
	switch f.Driver {
	case "", "auto", driver.Container, driver.MicroVM, driver.Native:
	default:
		return fmt.Errorf("unsupported driver %q", f.Driver)
	}
	if f.WorkingDir != "" && (!filepath.IsAbs(f.WorkingDir) || filepath.Clean(f.WorkingDir) != f.WorkingDir || strings.ContainsRune(f.WorkingDir, 0)) {
		return fmt.Errorf("invalid working_dir %q", f.WorkingDir)
	}
	if f.Resources.CPUs < 0 || f.Resources.MemoryMiB < 0 || f.Resources.DiskGiB < 0 || f.TTLSeconds < 0 {
		return errors.New("resources and ttl_seconds must be non-negative")
	}
	if f.SnapshotMemory && f.Driver != "" && f.Driver != "auto" && f.Driver != driver.MicroVM {
		return errors.New("snapshot_memory requires microvm driver")
	}
	for _, port := range f.PreviewPorts {
		if port < 1 || port > 65535 {
			return fmt.Errorf("invalid preview port %d", port)
		}
	}
	for _, e := range f.Env {
		if !strings.Contains(e, "=") || strings.ContainsRune(e, 0) {
			return fmt.Errorf("invalid env entry %q", e)
		}
	}
	if len(f.Packages) > 0 {
		f.AllowPackageInstall, f.WritableRoot = true, true
	}
	if f.Policy != nil {
		if err := f.Policy.Normalize(); err != nil {
			return err
		}
	}
	if len(f.CacheMounts) > 0 {
		if err := cachemount.Validate(cmp.Or(f.CacheProject, f.Name), f.CacheMounts); err != nil {
			return err
		}
	}
	return driver.ValidateImageVolumes(f.ImageVolumes)
}

// ResolveDriver picks the concrete driver for "auto" or empty driver based on host capabilities.
func (f *File) ResolveDriver(goos, goarch string, hasKVM, hasVZ bool) string {
	if f.Driver != "" && f.Driver != "auto" {
		return f.Driver
	}
	if goos == "darwin" {
		if goarch == "arm64" && hasVZ {
			return driver.MicroVM
		}
		return driver.Native
	}
	if goos == "linux" && hasKVM {
		return driver.MicroVM
	}
	return driver.Container
}

// ToDriverSpec converts the Sandboxfile into a local driver.Spec.
func (f *File) ToDriverSpec(resolvedDriver string) (driver.Spec, error) {
	if err := f.Validate(); err != nil {
		return driver.Spec{}, err
	}
	pol := f.Policy.Clone()
	if len(f.PreviewPorts) > 0 {
		if pol == nil {
			pol = &policy.Policy{Version: 1, Network: "none"}
		}
		pol.AllowPreviewPorts = slices.Clone(f.PreviewPorts)
	}
	netMode := driver.NetNone
	if pol != nil && pol.Network == "egress" {
		netMode = driver.NetEgress
	}
	project := f.CacheProject
	if project == "" && len(f.CacheMounts) > 0 {
		project = f.Name
	}
	return (driver.Spec{
		Driver: resolvedDriver, Mode: driver.ModeSession, Image: f.Image,
		Storage: cmp.Or(f.Storage, "local"), Network: netMode,
		CPUs: f.Resources.CPUs, MemoryMiB: f.Resources.MemoryMiB, DiskGiB: f.Resources.DiskGiB, HardDiskQuota: f.Resources.HardDiskQuota,
		WorkingDir: f.WorkingDir, Env: slices.Clone(f.Env),
		WritableRoot: f.WritableRoot, AllowPackageInstall: f.AllowPackageInstall, Policy: pol,
		CacheProject: project, CacheMounts: slices.Clone(f.CacheMounts), ImageVolumes: slices.Clone(f.ImageVolumes),
	}).WithDefaults(), nil
}

// ToTemplateJSON renders a cluster SandboxTemplate JSON object compatible with ServerConfig.Templates.
func (f *File) ToTemplateJSON(version string) ([]byte, error) {
	drv := f.Driver
	if drv == "" || drv == "auto" {
		drv = driver.MicroVM
	}
	spec, err := f.ToDriverSpec(drv)
	if err != nil {
		return nil, err
	}
	type tmplSpec struct {
		Kind                string               `json:"kind"`
		Driver              string               `json:"driver"`
		Image               string               `json:"image"`
		Storage             string               `json:"storage"`
		Network             driver.NetworkPolicy `json:"network"`
		CPUs                float64              `json:"cpus"`
		MemoryMiB           int                  `json:"memory_mib"`
		DiskGiB             int                  `json:"disk_gib"`
		HardDiskQuota       bool                 `json:"hard_disk_quota"`
		WorkingDir          string               `json:"working_dir"`
		WritableRoot        bool                 `json:"writable_root"`
		AllowPackageInstall bool                 `json:"allow_package_install"`
		CacheProject        string               `json:"cache_project"`
		CacheMounts         []cachemount.Mount   `json:"cache_mounts"`
		ImageVolumes        []driver.ImageVolume `json:"image_volumes"`
		Policy              *policy.Policy       `json:"policy"`
	}
	return json.MarshalIndent(struct {
		Name           string   `json:"name"`
		Version        string   `json:"version"`
		TTLSeconds     int      `json:"ttl_seconds"`
		SnapshotMemory bool     `json:"snapshot_memory"`
		Spec           tmplSpec `json:"spec"`
	}{
		Name: f.Name, Version: cmp.Or(version, "v1"), TTLSeconds: f.TTLSeconds, SnapshotMemory: f.SnapshotMemory,
		Spec: tmplSpec{
			Kind: "session", Driver: spec.Driver, Image: spec.Image, Storage: spec.Storage, Network: spec.Network,
			CPUs: spec.CPUs, MemoryMiB: spec.MemoryMiB, DiskGiB: spec.DiskGiB, HardDiskQuota: spec.HardDiskQuota,
			WorkingDir: spec.WorkingDir, WritableRoot: spec.WritableRoot, AllowPackageInstall: spec.AllowPackageInstall,
			CacheProject: spec.CacheProject, CacheMounts: spec.CacheMounts, ImageVolumes: spec.ImageVolumes, Policy: spec.Policy,
		},
	}, "", "  ")
}

func setJSONAnnotation(dst map[string]string, key string, v any) {
	if raw, err := json.Marshal(v); err == nil {
		dst[key] = string(raw)
	}
}

// ToK8sTemplateYAML renders a Kubernetes agents.x-k8s.io SandboxTemplate manifest without k8s.io deps.
func (f *File) ToK8sTemplateYAML(namespace, version string) ([]byte, error) {
	runtimeClass := "basalt-microvm"
	if f.Driver == driver.Container {
		runtimeClass = "basalt-container"
	}
	annotations := map[string]string{"basalt.io/template-version": cmp.Or(version, "v1")}
	if f.Policy != nil {
		setJSONAnnotation(annotations, "basalt.io/policy", f.Policy)
	}
	if len(f.PreviewPorts) > 0 {
		setJSONAnnotation(annotations, "basalt.io/preview-ports", f.PreviewPorts)
	}
	if len(f.CacheMounts) > 0 {
		setJSONAnnotation(annotations, "basalt.io/cache-mounts", f.CacheMounts)
	}
	return yaml.Marshal(map[string]any{
		"apiVersion": "extensions.agents.x-k8s.io/v1alpha1",
		"kind":       "SandboxTemplate",
		"metadata":   map[string]any{"name": f.Name, "namespace": cmp.Or(namespace, "default")},
		"spec": map[string]any{
			"podTemplate": map[string]any{
				"metadata": map[string]any{"annotations": annotations},
				"spec": map[string]any{
					"runtimeClassName":             runtimeClass,
					"automountServiceAccountToken": false,
					"containers": []map[string]any{{
						"name": "sandbox", "image": cmp.Or(f.Image, "alpine:latest"), "workingDir": f.WorkingDir,
					}},
				},
			},
		},
	})
}
