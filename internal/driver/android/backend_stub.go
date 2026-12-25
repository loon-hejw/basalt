//go:build !linux

package android

import (
	"errors"

	"github.com/hejw/basalt/internal/driver"
)

type Backend struct {
	driver.StubBackend
	cfg Config
}

func New(cfg Config) *Backend {
	return &Backend{
		StubBackend: driver.StubBackend{
			DriverName: driver.Android,
			Caps:       Capabilities(),
			Err:        errors.New("android driver requires a Linux host (ARM64 binderfs or KVM)"),
		},
		cfg: cfg.withDefaults(),
	}
}
