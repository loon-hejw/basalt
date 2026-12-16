//go:build linux

package isolation

import (
	"fmt"
	"os"

	"github.com/hejw/basalt/internal/driver/cdi"
)

// ResolveCDI validates and resolves requested CDI device IDs against the host
// CDI registry, failing closed if any declared device node does not exist as a
// real character or block device under /dev/.
func ResolveCDI(deviceIDs []string, dirs ...string) (cdi.ContainerEdits, error) {
	if len(deviceIDs) == 0 {
		return cdi.ContainerEdits{}, nil
	}
	reg, err := cdi.Load(dirs...)
	if err != nil {
		return cdi.ContainerEdits{}, err
	}
	edits, err := reg.Resolve(deviceIDs)
	if err != nil {
		return cdi.ContainerEdits{}, err
	}
	for _, dev := range edits.DeviceNodes {
		hostPath := dev.HostPath
		if hostPath == "" {
			hostPath = dev.Path
		}
		st, err := os.Stat(hostPath)
		if err != nil {
			return cdi.ContainerEdits{}, fmt.Errorf("CDI device %q unavailable on host: %w", hostPath, err)
		}
		if st.Mode()&os.ModeDevice == 0 {
			return cdi.ContainerEdits{}, fmt.Errorf("CDI path %q is not a device node", hostPath)
		}
	}
	return edits, nil
}
