package session

import (
	"context"
	"github.com/hejw/basalt/internal/rpc"
	"net"
)

func (m *Manager) processes(context.Context, Task, rpc.Request) (rpc.Result, error) {
	return rpc.Result{}, rpc.ErrUnknownTool
}
func (m *Manager) stopProcesses(context.Context, string) error    { return nil }
func (m *Manager) checkIdleProcesses(context.Context, Task) error { return nil }

func (m *Manager) DialProcessPort(context.Context, string, int) (net.Conn, error) {
	return nil, rpc.ErrUnknownTool
}

func (m *Manager) residentExec(context.Context, Task, rpc.Request) (rpc.Result, bool, error) {
	return rpc.Result{}, false, nil
}

func (m *Manager) quiesceProcesses(context.Context, string) error { return nil }
