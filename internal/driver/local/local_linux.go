package local

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/android"
	"github.com/hejw/basalt/internal/driver/container"
	"github.com/hejw/basalt/internal/driver/desktopvm"
	"github.com/hejw/basalt/internal/driver/microvm"
	"github.com/hejw/basalt/internal/state"
)

func useSystemStore() bool { return os.Geteuid() == 0 }

func userDataRoot(config string) (string, error) {
	base := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "share")
	}
	next := filepath.Join(base, "basalt")
	if _, err := os.Lstat(next); err == nil {
		return next, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	legacy := filepath.Join(config, "basalt")
	for _, name := range []string{"images", "layers", "containers", "sessions", "volumes", "pipelines"} {
		if info, err := os.Stat(filepath.Join(legacy, name)); err == nil && info.IsDir() {
			return legacy, nil
		}
	}
	return next, nil
}

func open(name string, o Options, root string) (driver.Backend, error) {
	switch name {
	case driver.Container:
		m, err := o.Sessions(root)
		if err != nil {
			return nil, err
		}
		return container.New(state.NewStore(root), m), nil
	case driver.MicroVM:
		return microvm.OpenBackend(cmp.Or(o.VMConfig, os.Getenv("BASALT_VM_CONFIG")), root, o.Executable)
	case driver.DesktopVM:
		return desktopvm.New(desktopvm.Config{
			StateDir:      root,
			BaseImagePath: os.Getenv("BASALT_WINDOWS_IMAGE"),
		}), nil
	case driver.Android:
		return android.New(android.Config{
			StateDir:    root,
			RuntimeMode: os.Getenv("BASALT_ANDROID_MODE"),
			BaseImage:   os.Getenv("BASALT_ANDROID_IMAGE"),
		}), nil
	default:
		return nil, fmt.Errorf("unsupported Linux driver %q (container, microvm, desktopvm or android)", name)
	}
}
