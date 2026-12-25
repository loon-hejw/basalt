//go:build !linux

package cni

import "github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"

func NewCalicoDriver(mode string, _ config.VirtualNodeConfig, _ config.VXLANConfig, _ config.IPIPConfig) Driver {
	return &errDriver{name: mode, msg: "calico driver requires Linux"}
}

func NewFlannelDriver(mode string, _ config.VirtualNodeConfig, _ config.VXLANConfig) Driver {
	return &errDriver{name: mode, msg: "flannel driver requires Linux"}
}

func NewWireGuardDriver(_ config.VirtualNodeConfig, _ config.WireGuardConfig) Driver {
	return &errDriver{name: "wireguard", msg: "wireguard driver requires Linux"}
}
