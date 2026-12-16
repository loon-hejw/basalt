// Package sandboxfile parses and validates declarative Sandboxfile manifests
// shared across local-first development and cluster/Kubernetes templates.
// It deliberately has zero dependency on cluster, containerd, or Kubernetes packages.
package sandboxfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/policy"
	"gopkg.in/yaml.v3"
)

const maxFileSize = 256 << 10

var namePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

var defaultNames = []string{"Sandboxfile", "Sandboxfile.yaml", "Sandboxfile.yml", "Sandboxfile.json"}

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
	CacheProject        string               `yaml:"cache_project" json:"cache_project,omitempty"`
	CacheMounts         []cachemount.Mount   `yaml:"cache_mounts" json:"cache_mounts,omitempty"`
	ImageVolumes        []driver.ImageVolume `yaml:"image_volumes" json:"image_volumes,omitempty"`
	PreviewPorts        []int                `yaml:"preview_ports" json:"preview_ports,omitempty"`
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
	if err := f.Validate(); err != nil {
		return nil, err
	}
	return &f, nil
}

// Load reads a Sandboxfile from path (or searches standard filenames in cwd if path is empty).
func Load(path string) (*File, string, error) {
	if path == "" {
		for _, candidate := range defaultNames {
			if st, err := os.Stat(candidate); err == nil && st.Mode().IsRegular() {
				path = candidate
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
	st, err := os.Stat(abs)
	if err != nil {
		return nil, "", err
	}
	if !st.Mode().IsRegular() || st.Size() > maxFileSize {
		return nil, "", errors.New("Sandboxfile must be a regular file up to 256 KiB")
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return nil, "", err
	}
	f, err := Parse(raw)
	if err != nil {
		return nil, "", err
	}
	return f, abs, nil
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
	if f.Resources.CPUs < 0 || f.Resources.MemoryMiB < 0 || f.Resources.DiskGiB < 0 {
		return errors.New("resources must be non-negative")
	}
	if f.TTLSeconds < 0 {
		return errors.New("ttl_seconds must be non-negative")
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
		f.AllowPackageInstall = true
		f.WritableRoot = true
	}
	if f.Policy != nil {
		if err := f.Policy.Normalize(); err != nil {
			return err
		}
	}
	if len(f.CacheMounts) > 0 {
		project := f.CacheProject
		if project == "" {
			project = f.Name
		}
		if err := cachemount.Validate(project, f.CacheMounts); err != nil {
			return err
		}
	}
	if err := driver.ValidateImageVolumes(f.ImageVolumes); err != nil {
		return err
	}
	return nil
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
	pol := f.Policy
	if len(f.PreviewPorts) > 0 {
		if pol == nil {
			pol = &policy.Policy{Version: 1, Network: "none"}
		} else {
			cp := *pol
			pol = &cp
		}
		pol.AllowPreviewPorts = append([]int(nil), f.PreviewPorts...)
	}
	netMode := driver.NetNone
	if pol != nil && pol.Network == "egress" {
		netMode = driver.NetEgress
	}
	storageProfile := f.Storage
	if storageProfile == "" {
		storageProfile = "local"
	}
	project := f.CacheProject
	if project == "" && len(f.CacheMounts) > 0 {
		project = f.Name
	}
	spec := driver.Spec{
		Driver:              resolvedDriver,
		Mode:                driver.ModeSession,
		Image:               f.Image,
		Storage:             storageProfile,
		Network:             netMode,
		CPUs:                f.Resources.CPUs,
		MemoryMiB:           f.Resources.MemoryMiB,
		DiskGiB:             f.Resources.DiskGiB,
		HardDiskQuota:       f.Resources.HardDiskQuota,
		WorkingDir:          f.WorkingDir,
		Env:                 append([]string(nil), f.Env...),
		WritableRoot:        f.WritableRoot,
		AllowPackageInstall: f.AllowPackageInstall,
		Policy:              pol,
		CacheProject:        project,
		CacheMounts:         append([]cachemount.Mount(nil), f.CacheMounts...),
		ImageVolumes:        append([]driver.ImageVolume(nil), f.ImageVolumes...),
	}
	return spec.WithDefaults(), nil
}

// ToTemplateJSON renders a cluster SandboxTemplate JSON object compatible with ServerConfig.Templates.
func (f *File) ToTemplateJSON(version string) ([]byte, error) {
	if version == "" {
		version = "v1"
	}
	drv := f.Driver
	if drv == "" || drv == "auto" {
		drv = driver.MicroVM
	}
	spec, err := f.ToDriverSpec(drv)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"name":            f.Name,
		"version":         version,
		"ttl_seconds":     f.TTLSeconds,
		"snapshot_memory": f.SnapshotMemory,
		"spec": map[string]any{
			"kind":                  "session",
			"driver":                spec.Driver,
			"image":                 spec.Image,
			"storage":               spec.Storage,
			"network":               spec.Network,
			"cpus":                  spec.CPUs,
			"memory_mib":            spec.MemoryMiB,
			"disk_gib":              spec.DiskGiB,
			"hard_disk_quota":       spec.HardDiskQuota,
			"working_dir":           spec.WorkingDir,
			"writable_root":         spec.WritableRoot,
			"allow_package_install": spec.AllowPackageInstall,
			"cache_project":         spec.CacheProject,
			"cache_mounts":          spec.CacheMounts,
			"image_volumes":         spec.ImageVolumes,
			"policy":                spec.Policy,
		},
	}
	return json.MarshalIndent(out, "", "  ")
}

// ToK8sTemplateYAML renders a Kubernetes agents.x-k8s.io SandboxTemplate manifest without k8s.io deps.
func (f *File) ToK8sTemplateYAML(namespace, version string) ([]byte, error) {
	if namespace == "" {
		namespace = "default"
	}
	if version == "" {
		version = "v1"
	}
	runtimeClass := "basalt-microvm"
	if f.Driver == driver.Container {
		runtimeClass = "basalt-container"
	}
	annotations := map[string]string{
		"basalt.io/template-version": version,
	}
	if f.Policy != nil {
		if raw, err := json.Marshal(f.Policy); err == nil {
			annotations["basalt.io/policy"] = string(raw)
		}
	}
	if len(f.PreviewPorts) > 0 {
		if raw, err := json.Marshal(f.PreviewPorts); err == nil {
			annotations["basalt.io/preview-ports"] = string(raw)
		}
	}
	if len(f.CacheMounts) > 0 {
		if raw, err := json.Marshal(f.CacheMounts); err == nil {
			annotations["basalt.io/cache-mounts"] = string(raw)
		}
	}
	img := f.Image
	if img == "" {
		img = "alpine:latest"
	}
	doc := map[string]any{
		"apiVersion": "extensions.agents.x-k8s.io/v1alpha1",
		"kind":       "SandboxTemplate",
		"metadata": map[string]any{
			"name":      f.Name,
			"namespace": namespace,
		},
		"spec": map[string]any{
			"podTemplate": map[string]any{
				"metadata": map[string]any{
					"annotations": annotations,
				},
				"spec": map[string]any{
					"runtimeClassName":             runtimeClass,
					"automountServiceAccountToken": false,
					"containers": []map[string]any{
						{
							"name":       "sandbox",
							"image":      img,
							"workingDir": f.WorkingDir,
						},
					},
				},
			},
		},
	}
	return yaml.Marshal(doc)
}
