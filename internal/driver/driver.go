// Package driver defines the lifecycle shared by local and scheduled workloads.
package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hejw/likedocker/internal/cachemount"
	"github.com/hejw/likedocker/internal/core/id"
	"github.com/hejw/likedocker/internal/core/safefs"
	"github.com/hejw/likedocker/internal/network"
	"github.com/hejw/likedocker/internal/policy"
	"github.com/hejw/likedocker/internal/rpc"
	"github.com/hejw/likedocker/internal/volume"
	"github.com/hejw/likedocker/internal/workspace"
)

type Mode string

const (
	ModeService Mode = "service"
	ModeSession Mode = "session"
	ModeJob     Mode = "job"
)

type NetworkPolicy string

const (
	NetNone   NetworkPolicy = "none"
	NetEgress NetworkPolicy = network.ModeEgress
	NetBridge NetworkPolicy = "bridge"
	NetHost   NetworkPolicy = network.ModeHost
)

const WarmPoolTenant = "@likedocker-warm-pool"
const (
	Container = "container"
	MicroVM   = "microvm"
	Native    = "native"
)

type Capabilities struct {
	Modes               []Mode
	Networks            []NetworkPolicy
	SupportsOCIImages   bool
	SupportsPortPublish bool
	SupportsRootless    bool
	SupportsColdMigrate bool
	SupportsPrivileged  bool
	KernelIsolation     bool
}

type ImageVolume struct {
	Image     string `json:"image" yaml:"image"`
	MountPath string `json:"mount_path" yaml:"mount_path"`
	ReadOnly  bool   `json:"read_only" yaml:"read_only"`
}

func ValidateImageVolumes(vols []ImageVolume) error {
	if len(vols) > 8 {
		return errors.New("at most 8 image_volumes are supported")
	}
	seen := map[string]bool{}
	for _, v := range vols {
		if v.Image == "" || len(v.Image) > 1024 || strings.ContainsAny(v.Image, " \t\n\r\x00") {
			return fmt.Errorf("invalid image_volume image %q", v.Image)
		}
		if !v.ReadOnly {
			return fmt.Errorf("image_volume %q must be read_only: true", v.MountPath)
		}
		if !filepath.IsAbs(v.MountPath) || filepath.Clean(v.MountPath) != v.MountPath || v.MountPath == "/" || strings.ContainsRune(v.MountPath, 0) {
			return fmt.Errorf("invalid image_volume mount_path %q", v.MountPath)
		}
		for _, reserved := range []string{"/proc", "/sys", "/dev", "/run/likedocker-trust"} {
			if v.MountPath == reserved || strings.HasPrefix(v.MountPath, reserved+"/") {
				return fmt.Errorf("image_volume mount_path %q conflicts with system path", v.MountPath)
			}
		}
		if seen[v.MountPath] {
			return fmt.Errorf("duplicate image_volume mount_path %q", v.MountPath)
		}
		seen[v.MountPath] = true
	}
	return nil
}

type Spec struct {
	HardDiskQuota       bool                  `json:"hard_disk_quota,omitempty"`
	WritableRoot        bool                  `json:"writable_root,omitempty"`
	AllowPackageInstall bool                  `json:"allow_package_install,omitempty"`
	ForkParent          string                `json:"fork_parent,omitempty"`
	CacheMounts         []cachemount.Mount    `json:"cache_mounts,omitempty"`
	CacheProject        string                `json:"cache_project,omitempty"`
	ImageVolumes        []ImageVolume         `json:"image_volumes,omitempty"`
	CDIDevices          []string              `json:"cdi_devices,omitempty"`
	Policy              *policy.Policy        `json:"policy,omitempty"`
	PolicyDigest        string                `json:"policy_digest,omitempty"`
	Tenant              string                `json:"tenant,omitempty"`
	Owner               string                `json:"owner,omitempty"`
	ID                  string                `json:"id,omitempty"`
	Name                string                `json:"name,omitempty"`
	Driver              string                `json:"driver,omitempty"`
	Mode                Mode                  `json:"mode"`
	Image               string                `json:"image,omitempty"`
	Template            string                `json:"template,omitempty"`
	Args                []string              `json:"args,omitempty"`
	Env                 []string              `json:"env,omitempty"`
	WorkingDir          string                `json:"working_dir,omitempty"`
	CPUs                float64               `json:"cpus,omitempty"`
	MemoryMiB           int                   `json:"memory_mib,omitempty"`
	DiskGiB             int                   `json:"disk_gib,omitempty"`
	Network             NetworkPolicy         `json:"network,omitempty"`
	Ports               []network.PortMapping `json:"ports,omitempty"`
	Mounts              []volume.Mount        `json:"mounts,omitempty"`
	Storage             string                `json:"storage,omitempty"`
	Workspace           *workspace.Ref        `json:"project,omitempty"`
	Privileged          bool                  `json:"privileged,omitempty"`
	Capabilities        []string              `json:"capabilities,omitempty"`
	Rootless            bool                  `json:"rootless,omitempty"`
	TimeoutSec          int                   `json:"timeout_seconds,omitempty"`
}

// RequiresDiskQuota keeps a cluster's legacy transfer reservation separate from
// an explicitly enforced limit. Local --disk has no scheduler reservation.
func (s Spec) RequiresDiskQuota() bool {
	return s.HardDiskQuota || s.Policy != nil && s.Policy.DiskGiB > 0 || s.Tenant == "" && s.DiskGiB > 0
}

func (s Spec) WithDefaults() Spec {
	if s.Network == "" {
		s.Network = NetNone
		if s.Mode == ModeService {
			s.Network = NetBridge
		}
	}
	return s
}

func (s Spec) CacheScope(runtimeID string) cachemount.Scope {
	scope := cachemount.Scope{Tenant: s.Tenant, Owner: s.Owner, Project: s.CacheProject, Runtime: runtimeID}
	if s.Workspace != nil {
		if scope.Project == "" {
			scope.Project = s.Workspace.Name
		}
		if scope.Tenant == "" {
			scope.Tenant = s.Workspace.Tenant
		}
		if scope.Owner == "" {
			scope.Owner = s.Workspace.Owner
		}
	}
	return scope
}

type Instance struct {
	IsolationMode string `json:"isolation_mode,omitempty"`
	ParentID      string `json:"parent_id,omitempty"`
	ID            string `json:"id"`
	Driver        string `json:"driver"`
	State         string `json:"state"`
	ExitCode      *int   `json:"exit_code,omitempty"`
	Spec          Spec   `json:"spec"`
}

type JobIO struct {
	// WorkspaceDir belongs to the caller. Its contents persist across stages.
	WorkspaceDir   string
	Stdin          io.Reader
	Stdout, Stderr io.Writer
}

// JobRunner waits for exit, streams logs and preserves the caller's workspace between stages.
type JobRunner interface {
	Name() string
	RunJob(context.Context, Spec, JobIO) (int, error)
}

type Backend interface {
	JobRunner
	Capabilities() Capabilities
	Doctor(context.Context) error
	Create(context.Context, Spec) (Instance, error)
	Start(context.Context, string) error
	Stop(context.Context, string) error
	Remove(context.Context, string, bool) error
	Inspect(context.Context, string) (Instance, error)
	List(context.Context) ([]Instance, error)
	Call(context.Context, string, rpc.Request) (rpc.Result, error)
}

func (s Spec) ValidateRoot(name string) error {
	if s.WritableRoot && (s.Image == "" || name == Native || s.Mode == ModeService) {
		return errors.New("writable_root requires an OCI sandbox image")
	}
	if s.AllowPackageInstall && (!s.WritableRoot || name != MicroVM || s.Mode != ModeSession) {
		return errors.New("allow_package_install requires a writable microVM image session")
	}
	return nil
}

func Validate(name string, c Capabilities, s Spec) error {
	if s.Driver == "" {
		s.Driver = name
	}
	if name == Native && s.RequiresDiskQuota() {
		return errors.New("native storage cannot enforce hard disk_gib")
	}
	if name == Container && s.Mode == ModeService && s.DiskGiB > 0 {
		return errors.New("hard disk_gib requires a sandbox session or job")
	}
	if err := s.ValidateRoot(name); err != nil {
		return err
	}
	if err := cachemount.Validate(s.CacheScope("").Project, s.CacheMounts); err != nil {
		return err
	}
	if len(s.CacheMounts) > 0 && (s.Mode == ModeService || s.Privileged || len(s.Mounts) > 0) {
		return errors.New("cache mounts require a sandbox session or isolated job")
	}
	if err := ValidateImageVolumes(s.ImageVolumes); err != nil {
		return err
	}
	if len(s.ImageVolumes) > 0 && !c.SupportsOCIImages {
		return fmt.Errorf("%s does not support OCI image_volumes", name)
	}
	if err := s.CheckPolicy(); err != nil {
		return err
	}
	if s.Driver != "" && s.Driver != name {
		return fmt.Errorf("driver %s cannot run a %s assignment", name, s.Driver)
	}
	if s.ID != "" && !id.Valid(s.ID) {
		return errors.New("invalid assigned instance ID")
	}
	if !slices.Contains(c.Modes, s.Mode) {
		return fmt.Errorf("%s does not support mode %q", name, s.Mode)
	}
	if s.Network != "" && !slices.Contains(c.Networks, s.Network) {
		return fmt.Errorf("%s does not support network %q", name, s.Network)
	}
	if s.Network == NetHost && (name != Container || s.Mode != ModeService || s.Rootless || s.Policy != nil || len(s.Ports) > 0) {
		return errors.New("host networking requires a local root container service without policy or published ports")
	}
	if len(s.Capabilities) > 0 {
		if _, err := policy.NormalizeCapabilities(s.Capabilities); err != nil {
			return err
		}
		if name != Container || s.Mode != ModeService || s.Rootless || s.Policy != nil || s.Privileged {
			return errors.New("capabilities require a local root restricted container service without policy")
		}
	}
	if s.Image != "" && (!c.SupportsOCIImages || s.Template != "") {
		return fmt.Errorf("%s requires a supported image or template source", name)
	}
	if s.Rootless && !c.SupportsRootless || s.Privileged && (!c.SupportsPrivileged || s.Rootless || s.Mode == ModeSession) {
		return fmt.Errorf("%s does not support the requested privileges", name)
	}
	if len(s.Ports) > 0 && (!c.SupportsPortPublish || s.Mode != ModeService || s.Network != NetBridge && s.Network != "") {
		return errors.New("port publishing requires a bridge service")
	}
	if len(s.Mounts) > 0 && (name != Container || s.Mode == ModeSession || s.Rootless) {
		return errors.New("host mounts require a local container service or job")
	}
	if math.IsNaN(s.CPUs) || math.IsInf(s.CPUs, 0) || (name != Container && s.CPUs != math.Trunc(s.CPUs)) {
		return errors.New("unsupported CPU quota for this driver")
	}
	if s.CPUs < 0 || s.MemoryMiB < 0 || s.DiskGiB < 0 || s.TimeoutSec < 0 {
		return errors.New("negative resource limit")
	}
	if s.WorkingDir != "" && (!filepath.IsAbs(s.WorkingDir) || filepath.Clean(s.WorkingDir) != s.WorkingDir) {
		return errors.New("working directory must be clean and absolute")
	}
	if s.Mode == ModeJob && name != Native {
		if err := safefs.WorkspaceTarget(s.WorkingDir); err != nil {
			return err
		}
	}
	if name == Native && s.WorkingDir != "" && s.WorkingDir != rpc.Workspace && !strings.HasPrefix(s.WorkingDir, rpc.Workspace+"/") {
		return errors.New("native working directory must be within /workspace")
	}
	for _, pair := range s.Env {
		key, _, ok := strings.Cut(pair, "=")
		if !ok || key == "" || strings.ContainsRune(pair, 0) {
			return errors.New("invalid workload environment")
		}
	}
	if s.Mode == ModeJob && len(s.Args) == 0 && s.Image == "" {
		return errors.New("job requires a command or an image default")
	}
	return nil
}
