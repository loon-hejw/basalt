package rpc

import (
	"encoding/json"

	"github.com/hejw/basalt/internal/procman"
)

// ManagedProcess dispatches the bounded control operations for both Linux
// backends. Only the backend knows how to launch a confined workload.
func ManagedProcess(m *procman.Manager, r Request, start func() (ProcessInfo, error)) (Result, error) {
	if err := r.validateProcess(); err != nil {
		return Result{}, err
	}
	var v any
	var err error
	switch r.Op {
	case OpProcessCapabilities:
		return Result{Stdout: ProcessCapability}, nil
	case OpProcessStart:
		v, err = start()
	case OpProcessList:
		v = m.List()
	case OpProcessRead:
		v, err = m.Read(r.ProcessID, r.Offset)
	case OpProcessSignal:
		v, err = m.Signal(r.ProcessID, r.Signal)
	case OpProcessResize:
		v, err = m.Resize(r.ProcessID, r.Rows, r.Cols)
	case OpProcessInput:
		v, err = m.Input(r.ProcessID, r.Data, r.EOF)
	default:
		return Result{}, ErrUnknownTool
	}
	if err != nil {
		return Result{}, err
	}
	data, err := json.Marshal(v)
	return Result{Data: data}, err
}
