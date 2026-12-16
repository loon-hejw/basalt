// Package state persists container metadata to disk so containers survive as
// manageable objects across CLI invocations (there is no daemon).
package state

import (
	"time"

	"github.com/hejw/likedocker/internal/core/taskstate"
	"github.com/hejw/likedocker/internal/network"
	"github.com/hejw/likedocker/internal/volume"
)

// Status values for a container's lifecycle.
const (
	StatusRunning = taskstate.Running
	StatusExited  = taskstate.Exited
	StatusStopped = taskstate.Stopped
)

type PortMapping = network.PortMapping
type Mount = volume.Mount

// Container is the on-disk metadata model, serialized to config.json.
type Container struct {
	Rootless   bool          `json:"rootless,omitempty"`
	ImageEnv   []string      `json:"image_env,omitempty"`
	Env        []string      `json:"env,omitempty"`
	WorkingDir string        `json:"working_dir,omitempty"`
	ServiceUID   int           `json:"service_uid,omitempty"`
	ServiceGID   int           `json:"service_gid,omitempty"`
	Restricted   bool          `json:"restricted,omitempty"`
	HostUserNS   bool          `json:"host_user_ns,omitempty"`
	NetworkMode  string        `json:"network_mode,omitempty"`
	Capabilities []string      `json:"capabilities,omitempty"`
	ID         string        `json:"id"`
	Name       string        `json:"name"`
	Image      string        `json:"image"`
	Cmd        []string      `json:"cmd"`
	Status     string        `json:"status"`
	PID        int           `json:"pid"`
	IP         string        `json:"ip,omitempty"`
	Ports      []PortMapping `json:"ports,omitempty"`
	Mounts     []Mount       `json:"mounts,omitempty"`
	CgroupID   string        `json:"cgroup_id,omitempty"`
	Rootfs     string        `json:"rootfs,omitempty"`
	HostVeth   string        `json:"host_veth,omitempty"`
	CreatedAt  time.Time     `json:"created_at"`
	ExitCode   *int          `json:"exit_code"`
}
