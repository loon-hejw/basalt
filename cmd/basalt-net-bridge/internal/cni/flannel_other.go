//go:build !linux

package cni

import (
	"context"
	"errors"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	corev1 "k8s.io/api/core/v1"
)

type FlannelDriver struct{ mode string }

func NewFlannelDriver(mode string, _ config.VirtualNodeConfig, _ config.VXLANConfig) *FlannelDriver {
	return &FlannelDriver{mode: mode}
}
func (d *FlannelDriver) Name() string { return d.mode }
func (d *FlannelDriver) Init(context.Context, *guard.SafetyGuard) (LocalEndpoint, error) {
	return LocalEndpoint{}, errors.New("flannel driver requires Linux")
}
func (d *FlannelDriver) ReconcilePeer(context.Context, *corev1.Node) (bool, error) {
	return false, errors.New("flannel driver requires Linux")
}
func (d *FlannelDriver) RemovePeer(context.Context, string) error { return nil }
func (d *FlannelDriver) Healthy() error                           { return errors.New("flannel driver requires Linux") }
func (d *FlannelDriver) Cleanup() error                           { return nil }
