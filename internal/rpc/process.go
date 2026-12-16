package rpc

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/procman"
)

const (
	// OpProcessReset is host-only and deliberately excluded from ValidateTool.
	OpProcessReset        = "process_reset"
	OpProcessCapabilities = "process_capabilities"
	ProcessCapability     = "process-v1"
	OpProcessStart        = "process_start"
	OpProcessList         = "process_list"
	OpProcessSignal       = "process_signal"
	OpProcessResize       = "process_resize"
	OpProcessRead         = "process_read"
	OpProcessInput        = "process_input"
)

type ProcessInfo = procman.Info
type ProcessPage = procman.Page
type ProcessFrame = procman.Frame

var ErrActiveProcesses = errors.New("sandbox has running background processes")
var ErrProcessNotFound = procman.ErrNotFound
var ErrProcessCapacity = procman.ErrCapacity

func IsProcessOp(op string) bool {
	switch op {
	case OpProcessCapabilities, OpProcessStart, OpProcessList, OpProcessSignal, OpProcessResize, OpProcessRead, OpProcessInput:
		return true
	}
	return false
}

func (r Request) validateProcess() error {
	switch r.Op {
	case OpProcessCapabilities, OpProcessList:
		return nil
	case OpProcessStart:
		if len(r.Args) == 0 || !r.PTY && (r.Rows != 0 || r.Cols != 0) || (r.Rows == 0) != (r.Cols == 0) {
			return errors.New("invalid process arguments or PTY dimensions")
		}
		for _, arg := range r.Args {
			if strings.ContainsRune(arg, 0) {
				return errors.New("invalid process argument")
			}
		}
		r.Op = OpExec
		return r.ValidateTool()
	}
	if !id.Valid(r.ProcessID) {
		return errors.New("invalid process ID")
	}
	switch r.Op {
	case OpProcessRead:
		if r.Offset < 0 {
			return errors.New("invalid output offset")
		}
	case OpProcessSignal:
		switch strings.TrimPrefix(strings.ToUpper(r.Signal), "SIG") {
		case "TERM", "INT", "KILL", "HUP":
		default:
			return errors.New("unsupported process signal")
		}
	case OpProcessResize:
		if r.Rows == 0 || r.Cols == 0 {
			return errors.New("rows and cols must be positive")
		}
	case OpProcessInput:
		if len(r.Data) > procman.MaxRead {
			return errors.New("process input exceeds 64 KiB")
		}
	}
	return nil
}

func CheckIdleProcesses(res Result) error {
	var list []ProcessInfo
	if err := json.Unmarshal(res.Data, &list); err != nil {
		return err
	}
	for _, p := range list {
		if p.State == "running" {
			return ErrActiveProcesses
		}
	}
	return nil
}
