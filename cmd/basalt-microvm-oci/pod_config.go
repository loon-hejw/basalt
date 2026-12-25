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

func ParseAnnotations(id string, annotations map[string]string) (PodMeta, error) {
	if !validContainerID.MatchString(id) {
		return PodMeta{}, fmt.Errorf("invalid OCI container ID %q", id)
	}
	meta := PodMeta{Role: RoleSandbox, SandboxID: id}
	switch t := annotations[criContainerTypeAnnotation]; t {
	case "", "sandbox":
	case "container":
		meta.Role, meta.SandboxID = RoleContainer, annotations[criSandboxIDAnnotation]
		if !validContainerID.MatchString(meta.SandboxID) {
			return PodMeta{}, errors.New("CRI container requires a valid io.kubernetes.cri.sandbox-id")
		}
	default:
		return PodMeta{}, fmt.Errorf("unsupported CRI container-type %q", t)
	}
	if raw := strings.TrimSpace(annotations[policyAnnotation]); raw != "" {
		var p policy.Policy
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return PodMeta{}, fmt.Errorf("invalid %s annotation: %w", policyAnnotation, err)
		}
		if err := p.Normalize(); err != nil {
			return PodMeta{}, fmt.Errorf("invalid %s policy: %w", policyAnnotation, err)
		}
		meta.Policy = &p
	}
	if raw := strings.TrimSpace(annotations[previewPortsAnnotation]); raw != "" {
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
	return OCIState{Version: "1.1.0", ID: c.ID, Status: c.Status, PID: c.PID, Bundle: c.Bundle, Annotations: c.Annotations}
}

type PodStore struct{ Root string }

func recordPath(root, dir, id string) (string, error) {
	if !validContainerID.MatchString(id) {
		return "", fmt.Errorf("invalid %s ID", strings.TrimSuffix(dir, "s"))
	}
	return filepath.Join(root, dir, id+".json"), nil
}

func saveRecord[T any](root, dir, id string, v T) error {
	p, err := recordPath(root, dir, id)
	if err != nil {
		return err
	}
	return storage.WriteJSON(p, v, 0700, 0600)
}

func loadRecord[T any](root, dir, id string) (T, error) {
	var v T
	p, err := recordPath(root, dir, id)
	if err != nil {
		return v, err
	}
	return v, storage.ReadJSON(p, &v)
}

func deleteRecord(root, dir, id string) error {
	p, err := recordPath(root, dir, id)
	if err != nil {
		return err
	}
	if err := os.Remove(p); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s PodStore) SavePod(p PodRecord) error                    { return saveRecord(s.Root, "pods", p.ID, p) }
func (s PodStore) LoadPod(id string) (PodRecord, error)         { return loadRecord[PodRecord](s.Root, "pods", id) }
func (s PodStore) DeletePod(id string) error                    { return deleteRecord(s.Root, "pods", id) }
func (s PodStore) SaveContainer(c ContainerRecord) error        { return saveRecord(s.Root, "containers", c.ID, c) }
func (s PodStore) LoadContainer(id string) (ContainerRecord, error) { return loadRecord[ContainerRecord](s.Root, "containers", id) }
func (s PodStore) DeleteContainer(id string) error              { return deleteRecord(s.Root, "containers", id) }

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
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			var c ContainerRecord
			if storage.ReadJSON(filepath.Join(s.Root, "containers", e.Name()), &c) == nil {
				out = append(out, c)
			}
		}
	}
	return out, nil
}
