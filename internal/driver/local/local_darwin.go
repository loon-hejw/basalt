package local

import (
	"fmt"
	"path/filepath"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/microvm"
	"github.com/hejw/basalt/internal/driver/native"
)

func useSystemStore() bool { return false }
func open(name string, o Options, root string) (driver.Backend, error) {
	if name == driver.MicroVM {
		return microvm.OpenVZ(o.VMConfig, root, o.Executable)
	}
	if name != driver.Native {
		return nil, fmt.Errorf("driver %s requires Linux; use native on macOS", name)
	}
	m, err := o.Sessions(root)
	if err != nil {
		return nil, err
	}
	return native.New(m), nil
}

func userDataRoot(config string) (string, error) { return filepath.Join(config, "basalt"), nil }
