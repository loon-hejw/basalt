//go:build !linux

package desktopvm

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
			DriverName: driver.DesktopVM,
			Caps:       Capabilities(),
			Err:        errors.New("desktopvm driver requires a Linux KVM host"),
		},
		cfg: cfg.withDefaults(),
	}
}
