// Package driver defines the lifecycle shared by local and scheduled workloads.
package driver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/network"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/volume"
	"github.com/hejw/basalt/internal/workspace"
)

type Mode string

const (
	ModeService Mode = "service"
	ModeSession Mode = "session"
	ModeJob     Mode = "job"
)

type NetworkPolicy string

const (
	NetNone        NetworkPolicy = "none"
	NetEgress      NetworkPolicy = network.ModeEgress
	NetBridge      NetworkPolicy = "bridge"
	NetHost        NetworkPolicy = network.ModeHost
	WarmPoolTenant               = "@basalt-warm-pool"
	Container                    = "container"
	MicroVM                      = "microvm"
	Native                       = "native"
	DesktopVM                    = "desktopvm"
	Android                      = "android"
)

type Capabilities struct {
	Modes                                                             []Mode
	Networks                                                          []NetworkPolicy
	SupportsOCIImages, SupportsPortPublish, SupportsRootless          bool
	SupportsColdMigrate, SupportsPrivileged, KernelIsolation          bool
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
		for _, reserved := range []string{"/proc", "/sys", "/dev", "/run/basalt-trust"} {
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

type BrowserProfileRef struct {
	ID   string `json:"id" yaml:"id"`
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty"`
}

var browserProfileIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

func ValidateBrowserProfile(ref *BrowserProfileRef) error {
	if ref == nil {
		return nil
	}
	if !browserProfileIDRe.MatchString(ref.ID) {
		return fmt.Errorf("invalid browser_profile id %q", ref.ID)
	}
	switch ref.Mode {
	case "", "rw", "ro":
		return nil
	default:
		return fmt.Errorf("invalid browser_profile mode %q (expected rw or ro)", ref.Mode)
	}
}

type Spec struct {
	HardDiskQuota       bool                  `json:"hard_disk_quota,omitempty"`
	WritableRoot        bool                  `json:"writable_root,omitempty"`
	AllowPackageInstall bool                  `json:"allow_package_install,omitempty"`
	ForkParent          string                `json:"fork_parent,omitempty"`
	CacheMounts         []cachemount.Mount    `json:"cache_mounts,omitempty"`
	CacheProject        string                `json:"cache_project,omitempty"`
	ImageVolumes        []ImageVolume         `json:"image_volumes,omitempty"`
	BrowserProfile      *BrowserProfileRef    `json:"browser_profile,omitempty"`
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
		scope.Project = cmp.Or(scope.Project, s.Workspace.Name)
		scope.Tenant = cmp.Or(scope.Tenant, s.Workspace.Tenant)
		scope.Owner = cmp.Or(scope.Owner, s.Workspace.Owner)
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
	WorkspaceDir   string
	Stdin          io.Reader
	Stdout, Stderr io.Writer
}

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
	s.Driver = cmp.Or(s.Driver, name)
	if name == Native && s.RequiresDiskQuota() {
		return errors.New("native storage cannot enforce hard disk_gib")
	}
	if name == Container && s.Mode == ModeService && s.DiskGiB > 0 {
		return errors.New("hard disk_gib requires a sandbox session or job")
	}
	for _, err := range []error{s.ValidateRoot(name), cachemount.Validate(s.CacheScope("").Project, s.CacheMounts), ValidateImageVolumes(s.ImageVolumes), ValidateBrowserProfile(s.BrowserProfile), s.CheckPolicy()} {
		if err != nil {
			return err
		}
	}
	if len(s.CacheMounts) > 0 && (s.Mode == ModeService || s.Privileged || len(s.Mounts) > 0) {
		return errors.New("cache mounts require a sandbox session or isolated job")
	}
	if len(s.ImageVolumes) > 0 && !c.SupportsOCIImages {
		return fmt.Errorf("%s does not support OCI image_volumes", name)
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
		if key, _, ok := strings.Cut(pair, "="); !ok || key == "" || strings.ContainsRune(pair, 0) {
			return errors.New("invalid workload environment")
		}
	}
	if s.Mode == ModeJob && len(s.Args) == 0 && s.Image == "" {
		return errors.New("job requires a command or an image default")
	}
	return nil
}

type Brancher interface {
	Fork(context.Context, string, []string) error
	Merge(context.Context, string) (*workspace.Report, error)
}

func ValidateFork(parent string, children []string) error {
	if !id.Valid(parent) || len(children) < 1 || len(children) > 32 {
		return errors.New("fork requires a valid parent and 1..32 children")
	}
	seen := map[string]bool{parent: true}
	for _, child := range children {
		if !id.Valid(child) || seen[child] {
			return errors.New("fork requires distinct sandbox IDs")
		}
		seen[child] = true
	}
	return nil
}

func (s Spec) WarmSource() Spec {
	if len(s.CacheMounts) > 0 && s.CacheProject == "" {
		s.CacheProject = WarmPoolTenant
	}
	s.Tenant, s.Owner, s.Workspace = WarmPoolTenant, "pool", nil
	if s.Policy != nil {
		p := *s.Policy
		p.Secrets = nil
		s.Policy, s.PolicyDigest = &p, p.Digest()
	}
	return s
}

type StubBackend struct {
	DriverName string
	Caps       Capabilities
	Err        error
}

func (b StubBackend) Name() string                                                 { return b.DriverName }
func (b StubBackend) Capabilities() Capabilities                                   { return b.Caps }
func (b StubBackend) Doctor(context.Context) error                                 { return b.Err }
func (b StubBackend) RunJob(context.Context, Spec, JobIO) (int, error)             { return -1, b.Err }
func (b StubBackend) Create(context.Context, Spec) (Instance, error)               { return Instance{}, b.Err }
func (b StubBackend) Start(context.Context, string) error                          { return b.Err }
func (b StubBackend) Stop(context.Context, string) error                           { return b.Err }
func (b StubBackend) Remove(context.Context, string, bool) error                   { return b.Err }
func (b StubBackend) Inspect(context.Context, string) (Instance, error)            { return Instance{}, b.Err }
func (b StubBackend) List(context.Context) ([]Instance, error)                     { return nil, b.Err }
func (b StubBackend) Call(context.Context, string, rpc.Request) (rpc.Result, error) { return rpc.Result{}, b.Err }

type MemEntry[T any] struct {
	Inst Instance
	Dir  string
	Data T
}

type MemRegistry[T any] struct {
	DriverName string
	Caps       Capabilities
	mu         sync.Mutex
	items      map[string]*MemEntry[T]
}

func NewMemRegistry[T any](name string, caps Capabilities) MemRegistry[T] {
	return MemRegistry[T]{DriverName: name, Caps: caps, items: map[string]*MemEntry[T]{}}
}

func (r *MemRegistry[T]) Name() string               { return r.DriverName }
func (r *MemRegistry[T]) Capabilities() Capabilities { return r.Caps }
func (r *MemRegistry[T]) WithLock(fn func())         { r.mu.Lock(); defer r.mu.Unlock(); fn() }
func (r *MemRegistry[T]) RunJob(context.Context, Spec, JobIO) (int, error) {
	return -1, fmt.Errorf("%s supports session mode only", r.DriverName)
}

func (r *MemRegistry[T]) PrepareSpec(spec Spec) (Spec, error) {
	spec = spec.WithDefaults()
	if err := Validate(r.DriverName, r.Caps, spec); err != nil {
		return Spec{}, err
	}
	if spec.ID == "" {
		var err error
		if spec.ID, err = id.New(); err != nil {
			return Spec{}, err
		}
	}
	return spec, nil
}

func (r *MemRegistry[T]) Put(spec Spec, isolation, dir string, data T) Instance {
	inst := Instance{ID: spec.ID, Driver: r.DriverName, IsolationMode: isolation, State: taskstate.Created, Spec: spec}
	r.WithLock(func() { r.items[spec.ID] = &MemEntry[T]{Inst: inst, Dir: dir, Data: data} })
	return inst
}

func (r *MemRegistry[T]) Get(sandboxID string) (h *MemEntry[T], err error) {
	r.WithLock(func() {
		var ok bool
		if h, ok = r.items[sandboxID]; !ok {
			err = os.ErrNotExist
		}
	})
	return h, err
}

func (r *MemRegistry[T]) SetState(sandboxID, state string) error {
	h, err := r.Get(sandboxID)
	if err == nil {
		r.WithLock(func() { h.Inst.State = state })
	}
	return err
}

func (r *MemRegistry[T]) Delete(sandboxID string) (dir string) {
	r.WithLock(func() {
		if h, ok := r.items[sandboxID]; ok {
			dir = h.Dir
			delete(r.items, sandboxID)
		}
	})
	return dir
}

func (r *MemRegistry[T]) Inspect(_ context.Context, sandboxID string) (inst Instance, err error) {
	r.WithLock(func() {
		if h, ok := r.items[sandboxID]; ok {
			inst = h.Inst
		} else {
			err = os.ErrNotExist
		}
	})
	return inst, err
}

func (r *MemRegistry[T]) List(_ context.Context) (out []Instance, _ error) {
	r.WithLock(func() {
		out = make([]Instance, 0, len(r.items))
		for _, h := range r.items {
			out = append(out, h.Inst)
		}
	})
	return out, nil
}

func ApplyPolicy(s *Spec) error {
	p := s.Policy.Clone()
	s.Policy = p
	if p == nil {
		s.PolicyDigest = ""
		return nil
	}
	if err := p.Normalize(); err != nil {
		return err
	}
	if s.Driver == Container || s.Driver == MicroVM {
		var writableDirs []string
		bootRoot := s.Driver == MicroVM && s.Image == ""
		if bootRoot {
			writableDirs = append(writableDirs, "/var/tmp")
		}
		for _, c := range s.CacheMounts {
			writableDirs = append(writableDirs, c.Target())
		}
		alias := ""
		if s.Mode == ModeJob {
			alias = s.WorkingDir
		}
		if err := p.ValidateMasks(s.WritableRoot || bootRoot || s.Mode == ModeService, alias, writableDirs); err != nil {
			return err
		}
	}
	if s.Privileged || s.Network == NetBridge || len(s.Ports) != 0 {
		return errors.New("policy requires an isolated workload with none or egress networking")
	}
	if s.Mode == ModeService && (p.DiskGiB > 0 || p.TimeoutSeconds > 0 || p.MaxOutputBytes > 0) {
		return errors.New("classic services cannot enforce policy disk_gib, timeout_seconds or max_output_bytes")
	}
	if err := p.CheckEnv(s.Env); err != nil {
		return err
	}
	s.Network = cmp.Or(s.Network, NetworkPolicy(p.Network))
	if p.Network == "none" && s.Network == NetEgress {
		return errors.New("network egress exceeds policy")
	}
	if s.Network == NetNone && len(p.Secrets) > 0 {
		return errors.New("credential bindings require egress")
	}
	if s.CPUs > 0 && p.CPUs > 0 && s.CPUs > p.CPUs {
		return errors.New("cpus exceeds policy")
	}
	s.CPUs = cmp.Or(s.CPUs, p.CPUs)
	for _, limit := range []struct {
		name  string
		value *int
		max   int
	}{{"memory_mib", &s.MemoryMiB, p.MemoryMiB}, {"disk_gib", &s.DiskGiB, p.DiskGiB}, {"timeout_seconds", &s.TimeoutSec, p.TimeoutSeconds}} {
		if limit.max > 0 && *limit.value > limit.max {
			return fmt.Errorf("%s exceeds policy", limit.name)
		}
		if *limit.value == 0 && (limit.name != "timeout_seconds" || s.Mode == ModeJob) {
			*limit.value = limit.max
		}
	}
	if s.Driver == Native {
		switch {
		case p.CPUs > 0:
			return errors.New("native cannot enforce hard cpus")
		case p.MemoryMiB > 0:
			return errors.New("native cannot enforce hard memory_mib")
		case p.PidsMax > 0:
			return errors.New("native cannot enforce pids_max")
		case p.DiskGiB > 0:
			return fmt.Errorf("%s storage cannot enforce hard disk_gib", s.Driver)
		}
	}
	s.Network = cmp.Or(s.Network, NetNone)
	p.Network = string(s.Network)
	if p.CPUs > 0 {
		p.CPUs = s.CPUs
	}
	if p.MemoryMiB > 0 {
		p.MemoryMiB = s.MemoryMiB
	}
	if p.DiskGiB > 0 {
		p.DiskGiB = s.DiskGiB
	}
	if s.TimeoutSec > 0 {
		p.TimeoutSeconds = s.TimeoutSec
		if s.Mode == ModeSession {
			s.TimeoutSec = 0
		}
	}
	s.PolicyDigest = p.Digest()
	return nil
}

func (s Spec) CheckPolicy() error { return ApplyPolicy(&s) }
