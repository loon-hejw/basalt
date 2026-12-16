package local

import (
	"fmt"
	"os"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container"
	"github.com/hejw/basalt/internal/driver/microvm"
	"github.com/hejw/basalt/internal/state"
)

func useSystemStore() bool { return os.Geteuid() == 0 }
func open(name string, o Options, root string) (driver.Backend, error) {
	switch name {
	case driver.Container:
		m, err := o.Sessions(root)
		if err != nil {
			return nil, err
		}
		return container.New(state.NewStore(root), m), nil
	case driver.MicroVM:
		path := o.VMConfig
		if path == "" {
			path = os.Getenv("BASALT_VM_CONFIG")
		}
		return microvm.OpenBackend(path, root, o.Executable)
	default:
		return nil, fmt.Errorf("unsupported Linux driver %q (container or microvm)", name)
	}
}
