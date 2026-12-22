//go:build !linux

package cni

import (
	"context"
	"errors"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	corev1 "k8s.io/api/core/v1"
)

type WireGuardDriver struct{}

func NewWireGuardDriver(_ config.VirtualNodeConfig, _ config.WireGuardConfig) *WireGuardDriver {
	return &WireGuardDriver{}
}
func (d *WireGuardDriver) Name() string { return "wireguard" }
func (d *WireGuardDriver) Init(context.Context, *guard.SafetyGuard) (LocalEndpoint, error) {
	return LocalEndpoint{}, errors.New("wireguard driver requires Linux")
}
func (d *WireGuardDriver) ReconcilePeer(context.Context, *corev1.Node) (bool, error) {
	return false, errors.New("wireguard driver requires Linux")
}
func (d *WireGuardDriver) RemovePeer(context.Context, string) error { return nil }
func (d *WireGuardDriver) Healthy() error                           { return errors.New("wireguard driver requires Linux") }
func (d *WireGuardDriver) Cleanup() error                           { return nil }
