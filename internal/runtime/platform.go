package runtime

import (
	"errors"
)

// ErrRequiresLinux is returned before a container operation touches host state.
var ErrRequiresLinux = errors.New("containers require Linux with cgroup v2. Run basalt on a Linux host, connect to it over SSH, or use a local Lima Linux VM")
