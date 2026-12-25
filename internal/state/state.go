// Package state persists container metadata to disk so containers survive across CLI invocations.
package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/network"
	"github.com/hejw/basalt/internal/volume"
)

const (
	StatusRunning = taskstate.Running
	StatusExited  = taskstate.Exited
	StatusStopped = taskstate.Stopped
	DefaultRoot   = storage.DefaultRoot
)

type PortMapping = network.PortMapping
type Mount = volume.Mount

type Container struct {
	Rootless     bool          `json:"rootless,omitempty"`
	ImageEnv     []string      `json:"image_env,omitempty"`
	Env          []string      `json:"env,omitempty"`
	WorkingDir   string        `json:"working_dir,omitempty"`
	ServiceUID   int           `json:"service_uid,omitempty"`
	ServiceGID   int           `json:"service_gid,omitempty"`
	Restricted   bool          `json:"restricted,omitempty"`
	HostUserNS   bool          `json:"host_user_ns,omitempty"`
	NetworkMode  string        `json:"network_mode,omitempty"`
	Capabilities []string      `json:"capabilities,omitempty"`
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	Image        string        `json:"image"`
	Cmd          []string      `json:"cmd"`
	Status       string        `json:"status"`
	PID          int           `json:"pid"`
	IP           string        `json:"ip,omitempty"`
	Ports        []PortMapping `json:"ports,omitempty"`
	Mounts       []Mount       `json:"mounts,omitempty"`
	CgroupID     string        `json:"cgroup_id,omitempty"`
	Rootfs       string        `json:"rootfs,omitempty"`
	HostVeth     string        `json:"host_veth,omitempty"`
	CreatedAt    time.Time     `json:"created_at"`
	ExitCode     *int          `json:"exit_code"`
}

func Refresh(c *Container) error {
	if c.Status != StatusRunning {
		return nil
	}
	if c.PID <= 0 {
		c.Status = StatusExited
		return nil
	}
	switch err := syscall.Kill(c.PID, 0); {
	case err == nil, errors.Is(err, syscall.EPERM):
		return nil
	case errors.Is(err, syscall.ESRCH), errors.Is(err, os.ErrProcessDone):
		c.Status = StatusExited
		return nil
	default:
		return err
	}
}

type Store struct{ Root string }

func NewStore(root string) *Store              { return &Store{Root: root} }
func DefaultStore() *Store                     { return NewStore(DefaultRoot) }
func (s *Store) containerDir(id string) string { return storage.ContainerDir(s.Root, id) }
func (s *Store) configPath(id string) string   { return filepath.Join(s.containerDir(id), "config.json") }

func (s *Store) Reconcile(c *Container) error {
	before := c.Status
	if err := Refresh(c); err != nil {
		return err
	}
	if c.Status != before {
		return s.Save(c)
	}
	return nil
}

func (s *Store) Save(c *Container) error {
	if err := validID(c.ID); err != nil {
		return err
	}
	if err := storage.PrivateStateRoot(s.Root); err != nil {
		return err
	}
	if err := storage.PrivateDirectory(filepath.Join(s.Root, "containers")); err != nil {
		return err
	}
	return storage.WriteJSON(s.configPath(c.ID), c, 0700, 0600)
}

func (s *Store) Load(id string) (*Container, error) {
	if err := validID(id); err != nil {
		return nil, err
	}
	if err := s.secureExisting(); err != nil {
		return nil, err
	}
	var c Container
	if err := storage.ReadJSON(s.configPath(id), &c); err != nil {
		return nil, fmt.Errorf("load container %q: %w", id, err)
	}
	if c.ID != id {
		return nil, fmt.Errorf("container identity mismatch for %q", id)
	}
	return &c, nil
}

func (s *Store) List() ([]*Container, error) {
	if err := s.secureExisting(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(s.Root, "containers"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	var out []*Container
	for _, e := range entries {
		if e.IsDir() {
			if c, err := s.Load(e.Name()); err == nil {
				out = append(out, c)
			}
		}
	}
	return out, nil
}

func (s *Store) Remove(id string) error {
	if err := validID(id); err != nil {
		return err
	}
	if err := os.RemoveAll(s.containerDir(id)); err != nil {
		return fmt.Errorf("remove container %q: %w", id, err)
	}
	return nil
}

func validID(id string) error {
	if !filepath.IsLocal(id) || id == "." || filepath.Base(id) != id {
		return fmt.Errorf("invalid container ID %q", id)
	}
	return nil
}

func (s *Store) secureExisting() error {
	dir := filepath.Join(s.Root, "containers")
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if err := storage.PrivateStateRoot(s.Root); err != nil {
		return err
	}
	return storage.PrivateDirectory(dir)
}
