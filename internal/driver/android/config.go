package android

import (
	"cmp"
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/hejw/basalt/internal/driver"
)

type Config struct {
	RuntimeMode, BaseImage, CuttlefishDir, StateDir, BinderfsRoot string
	DefaultWidth, DefaultHeight, DefaultDPI                       int
}

func (c Config) withDefaults() Config {
	if c.RuntimeMode == "" || c.RuntimeMode == "auto" {
		if runtime.GOARCH == "arm64" {
			c.RuntimeMode = "container"
		} else {
			c.RuntimeMode = "kvm"
		}
	}
	c.BinderfsRoot = cmp.Or(c.BinderfsRoot, "/dev/binderfs")
	if c.DefaultWidth <= 0 {
		c.DefaultWidth = 1080
	}
	if c.DefaultHeight <= 0 {
		c.DefaultHeight = 2400
	}
	if c.DefaultDPI <= 0 {
		c.DefaultDPI = 420
	}
	return c
}

func Capabilities() driver.Capabilities {
	return driver.Capabilities{
		Modes:             []driver.Mode{driver.ModeSession},
		Networks:          []driver.NetworkPolicy{driver.NetNone, driver.NetEgress},
		SupportsOCIImages: true, KernelIsolation: runtime.GOARCH != "arm64",
	}
}

func BinderfsPath(root, sandboxID string) (string, error) {
	if sandboxID == "" {
		return "", fmt.Errorf("empty sandbox id")
	}
	return filepath.Join(root, "basalt-"+sandboxID), nil
}
