package cluster

import (
	"github.com/hejw/basalt/internal/rpc"
)

type command struct {
	Children       []string    `json:"children,omitempty"`
	Op             string      `json:"op"`
	Task           Task        `json:"task"`
	Tool           rpc.Request `json:"tool,omitempty"`
	CheckpointID   string      `json:"checkpoint_id,omitempty"`
	CheckpointName string      `json:"checkpoint_name,omitempty"`
	ForkMode       string      `json:"fork_mode,omitempty"`
}

type observation struct {
	ResumeMode string      `json:"resume_mode,omitempty"`
	State      string      `json:"state"`
	Error      string      `json:"error,omitempty"`
	Result     *rpc.Result `json:"result,omitempty"`
	Checkpoint *Checkpoint `json:"checkpoint,omitempty"`
	DiskMS     int64       `json:"disk_ms,omitempty"`
	BootMS     int64       `json:"boot_ms,omitempty"`
}
