package cluster

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/cdi"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
)

type Principal struct {
	Tenant      string   `json:"tenant"`
	Owner       string   `json:"owner"`
	Permissions []string `json:"permissions"`
}

func (p Principal) valid() bool {
	if p.Tenant == poolTenant || p.Tenant == "" || p.Owner == "" {
		return false
	}
	_, err := (workspace.Ref{Tenant: p.Tenant, Owner: p.Owner, Name: "identity"}).Bind(0)
	return err == nil
}

func (p Principal) allows(action string) bool { return slices.Contains(p.Permissions, action) }

func (p Principal) cachePermission(spec Spec) error {
	for _, m := range spec.CacheMounts {
		if m.Mode == "locked" && !p.allows("cache_publish") {
			return problem(403, "cache_publish permission required for a locked dependency cache")
		}
	}
	return nil
}

type Spec struct {
	WritableRoot        bool                 `json:"writable_root,omitempty"`
	AllowPackageInstall bool                 `json:"allow_package_install,omitempty"`
	DiskQuota           bool                 `json:"hard_disk_quota,omitempty"`
	CacheMounts         []cachemount.Mount   `json:"cache_mounts,omitempty"`
	CacheProject        string               `json:"cache_project,omitempty"`
	ImageVolumes        []driver.ImageVolume `json:"image_volumes,omitempty"`
	Policy              *policy.Policy       `json:"policy,omitempty"`
	PolicyDigest        string               `json:"policy_digest,omitempty"`
	WorkingDir          string               `json:"working_dir,omitempty"`
	Driver              string               `json:"driver,omitempty"`
	Image               string               `json:"image,omitempty"`
	Network             driver.NetworkPolicy `json:"network,omitempty"`
	Kind                string               `json:"kind"`
	Storage             string               `json:"storage"`
	Arch                string               `json:"arch,omitempty"`
	Workspace           string               `json:"workspace_id,omitempty"`
	CPUs                float64              `json:"cpus"`
	Memory              int                  `json:"memory_mib"`
	Disk                int                  `json:"disk_gib"`
	GPUs                int                  `json:"gpus,omitempty"`
	CDIDevices          []string             `json:"cdi_devices,omitempty"`
	Args                []string             `json:"args,omitempty"`
	Timeout             int                  `json:"timeout_seconds,omitempty"`
}

func (s Spec) backend() string {
	if s.Driver == "" {
		return driver.MicroVM
	}
	return s.Driver
}

func (t Task) workload() driver.Spec {
	mode := driver.ModeSession
	if t.Spec.Kind != "session" {
		mode = driver.ModeJob
	}
	var ref *workspace.Ref
	if t.Spec.Workspace != "" {
		ref = &workspace.Ref{Tenant: t.Tenant, Owner: t.Owner, Name: t.Spec.Workspace}
	}
	return driver.Spec{HardDiskQuota: t.Spec.DiskQuota, WritableRoot: t.Spec.WritableRoot, AllowPackageInstall: t.Spec.AllowPackageInstall, ForkParent: t.ForkParent, CacheMounts: t.Spec.CacheMounts, CacheProject: t.Spec.CacheProject, ImageVolumes: t.Spec.ImageVolumes, CDIDevices: t.Spec.CDIDevices, Policy: t.Spec.Policy, PolicyDigest: t.Spec.PolicyDigest, ID: t.ID, Driver: t.Spec.backend(), Tenant: t.Tenant, Owner: t.Owner, Mode: mode, Workspace: ref,
		WorkingDir: t.Spec.WorkingDir, Storage: t.Spec.Storage, Network: t.Spec.Network, Image: t.Spec.Image, Args: t.Spec.Args, TimeoutSec: t.Spec.Timeout,
		CPUs: t.Spec.CPUs, MemoryMiB: t.Spec.Memory, DiskGiB: t.Spec.Disk}
}

func (s *Spec) normalize(p Principal) error {
	project := s.CacheProject
	if project == "" {
		project = s.Workspace
	}
	if err := cachemount.Validate(project, s.CacheMounts); err != nil {
		return err
	}
	switch s.backend() {
	case driver.MicroVM:
		s.Driver = driver.MicroVM
	case driver.Native, driver.Container:
		if s.Storage == "" {
			s.Storage = "local"
		}
	default:
		return errors.New("unknown isolation driver")
	}
	if s.Image != "" && (s.Driver == driver.Native || len(s.Image) > 1024 || strings.ContainsAny(s.Image, " \t\n\x00")) {
		return errors.New("invalid or unsupported OCI image")
	}
	if err := driver.ValidateImageVolumes(s.ImageVolumes); err != nil {
		return err
	}
	if len(s.ImageVolumes) > 0 && s.backend() == driver.Native {
		return errors.New("native driver does not support OCI image_volumes")
	}
	if s.backend() == driver.Native && s.DiskQuota {
		return errors.New("native cannot enforce hard_disk_quota")
	}
	if s.GPUs < 0 || s.GPUs > 8 {
		return errors.New("gpus must be between 0 and 8")
	}
	if (s.GPUs > 0 || len(s.CDIDevices) > 0) && s.backend() != driver.Container {
		return errors.New("CDI GPU attachment is currently supported only on the container driver")
	}
	for _, dev := range s.CDIDevices {
		if !cdi.ValidDeviceID(dev) {
			return fmt.Errorf("invalid CDI device ID %q", dev)
		}
	}
	if len(s.CDIDevices) > 0 && s.GPUs == 0 {
		s.GPUs = len(s.CDIDevices)
	}
	rootSpec := (Task{Spec: *s}).workload()
	if s.Kind == "" {
		rootSpec.Mode = driver.ModeSession
	}
	if err := rootSpec.ValidateRoot(s.backend()); err != nil {
		return err
	}
	s.PolicyDigest = ""
	if s.Policy != nil {
		// Legacy clients send a stage budget even when they did not request
		// a filesystem quota. Admit that budget within the operator ceiling.
		if s.backend() == driver.Container && !s.DiskQuota && s.Policy.DiskGiB > 0 && s.Disk > s.Policy.DiskGiB {
			s.Disk = s.Policy.DiskGiB
		}
		d := (Task{Spec: *s}).workload()
		if s.Kind == "" {
			d.Mode = driver.ModeSession
		}
		if err := driver.ApplyPolicy(&d); err != nil {
			return err
		}
		s.Policy = d.Policy
		s.CPUs, s.Memory, s.Disk, s.Timeout, s.Network, s.PolicyDigest = d.CPUs, d.MemoryMiB, d.DiskGiB, d.TimeoutSec, d.Network, d.PolicyDigest
	}
	if s.Network == "" {
		s.Network = driver.NetNone
	}
	if s.Network != driver.NetNone && s.Network != driver.NetEgress {
		return errors.New("unsupported sandbox network")
	}
	if s.Kind == "" {
		s.Kind = "session"
	}
	if s.CPUs == 0 {
		s.CPUs = 2
	}
	if s.Memory == 0 {
		s.Memory = 2048
	}
	// Old Pipeline clients send an implicit transfer budget on stages. New
	// sessions and jobs always require a worker with filesystem enforcement.
	s.DiskQuota = s.backend() == driver.Container && (s.Kind != "stage" || s.DiskQuota || s.Policy != nil && s.Policy.DiskGiB > 0)
	if s.DiskQuota {
		for _, mt := range s.CacheMounts {
			if mt.Mode != "readonly" {
				return errors.New("hard disk_gib requires read-only external cache mounts")
			}
		}
	}
	if s.Disk == 0 {
		s.Disk = 8
	}
	if s.Storage == "" || len(s.Storage) > 128 || strings.ContainsRune(s.Storage, 0) {
		return errors.New("a storage profile is required")
	}
	if math.IsNaN(s.CPUs) || math.IsInf(s.CPUs, 0) || s.CPUs < 0.01 || s.CPUs > 32 {
		return errors.New("CPU quota must be between 0.01 and 32")
	}
	if s.Driver != driver.Container && s.CPUs != math.Trunc(s.CPUs) {
		return errors.New("this driver requires an integral CPU count")
	}
	if s.Memory < 256 || s.Memory > 131072 || s.Disk < 1 || s.Disk > 1024 {
		return errors.New("invalid memory or disk allowance")
	}
	if s.Arch != "" && s.Arch != "amd64" && s.Arch != "arm64" {
		return errors.New("invalid architecture")
	}
	if s.Kind == "stage" && s.Workspace != "" {
		return errors.New("stages cannot bind a project workspace")
	}
	if s.Workspace != "" {
		if _, err := (workspace.Ref{Tenant: p.Tenant, Owner: p.Owner, Name: s.Workspace}).Bind(0); err != nil {
			return err
		}
	}
	if s.WorkingDir != "" && (s.Kind != "stage") {
		return errors.New("invalid stage working directory")
	}
	if err := safefs.WorkspaceTarget(s.WorkingDir); err != nil {
		return err
	}
	switch s.Kind {
	case "job", "stage":
		for _, arg := range s.Args {
			if strings.ContainsRune(arg, 0) {
				return errors.New("command arguments cannot contain NUL")
			}
		}
		return (rpc.Request{Op: rpc.OpExec, Args: s.Args, Timeout: s.Timeout}).ValidateTool()
	case "session":
		if len(s.Args) > 0 || s.Timeout != 0 {
			return errors.New("only jobs accept a command and timeout")
		}
		s.Args = nil
	default:
		return errors.New("kind must be session, job or stage")
	}
	return nil
}

type Task struct {
	traceparent       string
	JobReceipt        bool        `json:"job_receipt,omitempty"`
	ResumeMode        string      `json:"resume_mode,omitempty"`
	AllowDiskFallback bool        `json:"allow_disk_fallback,omitempty"`
	ForkParent        string      `json:"fork_parent,omitempty"`
	ID                string      `json:"id"`
	Tenant            string      `json:"tenant"`
	Owner             string      `json:"owner"`
	Spec              Spec        `json:"spec"`
	State             string      `json:"state"`
	RecoveryFrom      string      `json:"-"`
	Node              string      `json:"node_id,omitempty"`
	Arch              string      `json:"arch,omitempty"`
	Kernel            string      `json:"kernel_sha256,omitempty"`
	Template          string      `json:"template_version,omitempty"`
	Provisioned       bool        `json:"provisioned"`
	Deleting          bool        `json:"deleting,omitempty"`
	Failure           string      `json:"error,omitempty"`
	Result            *rpc.Result `json:"result,omitempty"`
	Created           time.Time   `json:"created_at"`
	Queued            time.Time   `json:"queued_at"`
	Placed            *time.Time  `json:"placed_at,omitempty"`
	Ready             *time.Time  `json:"ready_at,omitempty"`
	FirstExec         *time.Time  `json:"first_exec_at,omitempty"`
	DiskMS            int64       `json:"disk_ms"`
	BootMS            int64       `json:"boot_ms"`
}

type Offer struct {
	JobReceipts    bool     `json:"job_receipts,omitempty"`
	MemorySnapshot bool     `json:"memory_snapshot,omitempty"`
	Preview        bool     `json:"preview,omitempty"`
	Processes      bool     `json:"processes,omitempty"`
	DiskQuota      bool     `json:"hard_disk_quota,omitempty"`
	WritableRoot   bool     `json:"writable_root,omitempty"`
	PackageInstall bool     `json:"package_install,omitempty"`
	Isolation      string   `json:"isolation_mode,omitempty"`
	Fork           bool     `json:"fork,omitempty"`
	CacheMounts    bool     `json:"cache_mounts,omitempty"`
	WarmClaims     bool     `json:"warm_claims,omitempty"`
	Policy         bool     `json:"policy_v1,omitempty"`
	Template       string   `json:"template,omitempty"`
	Arch           string   `json:"arch"`
	Profiles       []string `json:"profiles"`
	OCI            bool     `json:"oci"`
	Offline        bool     `json:"offline"`
	Stages         bool     `json:"stages"`
}

const workerProtocol = 2

type Report struct {
	Protocol        int              `json:"protocol"`
	Drivers         []string         `json:"drivers,omitempty"`
	Backends        map[string]Offer `json:"backends,omitempty"`
	Runtime         string           `json:"runtime"`
	Arch            string           `json:"arch"`
	Kernel          string           `json:"kernel_sha256"`
	Template        string           `json:"template_version"`
	Profiles        []string         `json:"profiles"`
	CPUs            int              `json:"allocatable_cpus"`
	Memory          int              `json:"allocatable_memory_mib"`
	GPUs            int              `json:"allocatable_gpus,omitempty"`
	StartSlots      int              `json:"start_slots"`
	AvailableMemory int              `json:"host_available_memory_mib"`
	Live            []string         `json:"live"`
}

func (r Report) valid() bool {
	if r.CPUs < 0 || r.Memory < 0 || r.GPUs < 0 || r.StartSlots < 1 || r.Arch != "arm64" && r.Arch != "amd64" {
		return false
	}
	if r.Protocol != workerProtocol || len(r.Drivers) == 0 {
		return false
	}
	for _, name := range r.Drivers {
		o, ok := r.Backends[name]
		if !ok || o.Arch != r.Arch || o.Template == "" {
			return false
		}
		switch name {
		case driver.MicroVM:
			if r.Kernel == "" || r.Template == "" {
				return false
			}
		case driver.Container, driver.Native:
		default:
			return false
		}
	}
	return true
}

type errorKind int

const (
	invalid errorKind = iota
	missing
	unavailable
	quota
)

type taskError struct {
	kind    errorKind
	message string
}

func (e *taskError) Error() string { return e.message }

func taskProblem(kind errorKind, message string) error { return &taskError{kind, message} }

func conflict(state string) error {
	return taskProblem(unavailable, fmt.Sprintf("operation unavailable in state %s", state))
}

func validWorker(id string) bool {
	return filepath.IsLocal(id) && id != "." && !strings.ContainsAny(id, "/*:") && id != controllerName
}

const (
	opStatus          = "status"
	opStart           = "start"
	opPause           = "pause"
	opResume          = "resume"
	opCheckpoint      = "checkpoint"
	opRewind          = "rewind"
	opStop            = "stop"
	opCall            = "call"
	opRemove          = "remove"
	opDiscard         = "discard-snapshot"
	permissionRead    = "read"
	permissionExecute = "execute"
	permissionManage  = "manage"
	permissionNodes   = "nodes"
)
