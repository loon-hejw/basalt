//go:build !linux

package cni

import (
	"context"
	"errors"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/guard"
	corev1 "k8s.io/api/core/v1"
)

type CalicoDriver struct{ mode string }

func NewCalicoDriver(mode string, _ config.VirtualNodeConfig, _ config.VXLANConfig, _ config.IPIPConfig) *CalicoDriver {
	return &CalicoDriver{mode: mode}
}
func (d *CalicoDriver) Name() string { return d.mode }
func (d *CalicoDriver) Init(context.Context, *guard.SafetyGuard) (LocalEndpoint, error) {
	return LocalEndpoint{}, errors.New("calico driver requires Linux")
}
func (d *CalicoDriver) ReconcilePeer(context.Context, *corev1.Node) (bool, error) {
	return false, errors.New("calico driver requires Linux")
}
func (d *CalicoDriver) RemovePeer(context.Context, string) error { return nil }
func (d *CalicoDriver) Healthy() error                           { return errors.New("calico driver requires Linux") }
func (d *CalicoDriver) Cleanup() error                           { return nil }
