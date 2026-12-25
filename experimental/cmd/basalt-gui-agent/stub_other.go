//go:build !linux

package main

import (
	"context"
	"errors"

	"github.com/hejw/basalt/internal/rpc"
)

func handleGUICall(_ context.Context, _ string, _ rpc.Request) (rpc.Result, error) {
	return rpc.Result{}, errors.New("basalt-gui-agent X11 backend is only supported on Linux")
}
