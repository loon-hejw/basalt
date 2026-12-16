// Command basalt-microvm-oci implements an OCI Runtime v1.1/v1.2 CLI
// backed by Firecracker KVM MicroVMs for Kubernetes RuntimeClass
// "basalt-microvm" via containerd-shim-basalt-v2.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/ocispec"
	"github.com/hejw/basalt/internal/policy"
)

const (
	criContainerTypeAnnotation = "io.kubernetes.cri.container-type"
	criSandboxIDAnnotation     = "io.kubernetes.cri.sandbox-id"
	policyAnnotation           = "basalt.io/policy"
	previewPortsAnnotation     = "basalt.io/preview-ports"
)

type ContainerRole string

const (
	RoleSandbox   ContainerRole = "sandbox"
	RoleContainer ContainerRole = "container"
)

var validContainerID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

type PodMeta struct {
	Role         ContainerRole
	SandboxID    string
	Policy       *policy.Policy
	PreviewPorts []int
}

type OCIState struct {
	Version     string            `json:"ociVersion"`
	ID          string            `json:"id"`
	Status      string            `json:"status"`
	PID         int               `json:"pid,omitempty"`
	Bundle      string            `json:"bundle"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type PodRecord struct {
	ID        string    `json:"id"`
	TaskID    string    `json:"task_id"`
	ToolsSock string    `json:"tools_sock"`
	NetNSPath string    `json:"netns_path,omitempty"`
	TapName   string    `json:"tap_name,omitempty"`
	GuestIP   string    `json:"guest_ip,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type ContainerRecord struct {
	ID          string            `json:"id"`
	SandboxID   string            `json:"sandbox_id"`
	Role        ContainerRole     `json:"role"`
	Status      string            `json:"status"`
	PID         int               `json:"pid,omitempty"`
	ProcessID   string            `json:"process_id,omitempty"`
	Bundle      string            `json:"bundle"`
	Args        []string          `json:"args,omitempty"`
	Env         []string          `json:"env,omitempty"`
	WorkingDir  string            `json:"working_dir,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
}

// ParseAnnotations classifies the CRI container role and validates basalt.io/* annotations.
func ParseAnnotations(id string, annotations map[string]string) (PodMeta, error) {
	if !validContainerID.MatchString(id) {
		return PodMeta{}, fmt.Errorf("invalid OCI container ID %q", id)
	}
	meta := PodMeta{Role: RoleSandbox, SandboxID: id}
	if t := annotations[criContainerTypeAnnotation]; t != "" {
		switch t {
		case "sandbox":
			meta.Role = RoleSandbox
			meta.SandboxID = id
		case "container":
			meta.Role = RoleContainer
			sid := annotations[criSandboxIDAnnotation]
			if !validContainerID.MatchString(sid) {
				return PodMeta{}, errors.New("CRI container requires a valid io.kubernetes.cri.sandbox-id")
			}
			meta.SandboxID = sid
		default:
			return PodMeta{}, fmt.Errorf("unsupported CRI container-type %q", t)
		}
	}
	if raw, ok := annotations[policyAnnotation]; ok && strings.TrimSpace(raw) != "" {
		var p policy.Policy
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return PodMeta{}, fmt.Errorf("invalid %s annotation: %w", policyAnnotation, err)
		}
		if err := p.Normalize(); err != nil {
			return PodMeta{}, fmt.Errorf("invalid %s policy: %w", policyAnnotation, err)
		}
		meta.Policy = &p
	}
	if raw, ok := annotations[previewPortsAnnotation]; ok && strings.TrimSpace(raw) != "" {
		var ports []int
		if err := json.Unmarshal([]byte(raw), &ports); err != nil {
			return PodMeta{}, fmt.Errorf("invalid %s annotation: %w", previewPortsAnnotation, err)
		}
		for _, port := range ports {
			if port < 1 || port > 65535 {
				return PodMeta{}, fmt.Errorf("invalid preview port %d", port)
			}
		}
		meta.PreviewPorts = ports
	}
	return meta, nil
}

// ExtractBlockDevices validates CSI volumeMode=Block devices declared in an OCI bundle.
func ExtractBlockDevices(b *ocispec.Bundle) ([]string, error) {
	if b == nil || b.Linux == nil {
		return nil, nil
	}
	var devs []string
	for _, d := range b.Linux.Devices {
		if d.Type != "b" {
			continue
		}
		if !filepath.IsAbs(d.Path) || filepath.Clean(d.Path) != d.Path || strings.Contains(d.Path, "..") || !strings.HasPrefix(d.Path, "/dev/") {
			return nil, fmt.Errorf("unsupported block device path %q", d.Path)
		}
		devs = append(devs, d.Path)
	}
	return devs, nil
}

func (c ContainerRecord) OCIState() OCIState {
	return OCIState{
		Version:     "1.1.0",
		ID:          c.ID,
		Status:      c.Status,
		PID:         c.PID,
		Bundle:      c.Bundle,
		Annotations: c.Annotations,
	}
}

type PodStore struct {
	Root string
}

func (s PodStore) podPath(id string) string       { return filepath.Join(s.Root, "pods", id+".json") }
func (s PodStore) containerPath(id string) string { return filepath.Join(s.Root, "containers", id+".json") }

func (s PodStore) SavePod(p PodRecord) error {
	if !validContainerID.MatchString(p.ID) {
		return errors.New("invalid pod ID")
	}
	return storage.WriteJSON(s.podPath(p.ID), p, 0700, 0600)
}

func (s PodStore) LoadPod(id string) (PodRecord, error) {
	var p PodRecord
	if !validContainerID.MatchString(id) {
		return p, errors.New("invalid pod ID")
	}
	err := storage.ReadJSON(s.podPath(id), &p)
	return p, err
}

func (s PodStore) DeletePod(id string) error {
	if !validContainerID.MatchString(id) {
		return errors.New("invalid pod ID")
	}
	err := os.Remove(s.podPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s PodStore) SaveContainer(c ContainerRecord) error {
	if !validContainerID.MatchString(c.ID) {
		return errors.New("invalid container ID")
	}
	return storage.WriteJSON(s.containerPath(c.ID), c, 0700, 0600)
}

func (s PodStore) LoadContainer(id string) (ContainerRecord, error) {
	var c ContainerRecord
	if !validContainerID.MatchString(id) {
		return c, errors.New("invalid container ID")
	}
	err := storage.ReadJSON(s.containerPath(id), &c)
	return c, err
}

func (s PodStore) DeleteContainer(id string) error {
	if !validContainerID.MatchString(id) {
		return errors.New("invalid container ID")
	}
	err := os.Remove(s.containerPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s PodStore) ListContainers() ([]ContainerRecord, error) {
	entries, err := os.ReadDir(filepath.Join(s.Root, "containers"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]ContainerRecord, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var c ContainerRecord
		if err := storage.ReadJSON(filepath.Join(s.Root, "containers", e.Name()), &c); err == nil {
			out = append(out, c)
		}
	}
	return out, nil
}
