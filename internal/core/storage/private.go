package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// PrivateStateRoot may harden an existing basalt store. Never chmod a
// populated unrelated directory supplied as --root.
func PrivateStateRoot(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	if abs == "/" || abs == home || abs == filepath.Clean(os.TempDir()) {
		return fmt.Errorf("expected a dedicated basalt state directory: %s", path)
	}
	return privateDirectory(abs, true)
}

func PrivateDirectory(path string) error { return privateDirectory(path, false) }

func privateDirectory(path string, stateRoot bool) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil {
		return err
	}
	if int(st.Uid) != os.Geteuid() || st.Mode&unix.S_ISVTX != 0 {
		return fmt.Errorf("unexpected owner or mode on state directory %s", path)
	}
	if stateRoot && st.Mode&07777 != 0700 {
		for {
			names, err := f.Readdirnames(32)
			for _, name := range names {
				switch name {
				case "volumes", "containers", "images", "layers", "layers.lock", "roots", "image-roots", "service-subids", "network", "networks", "sandboxes", "tasks", "sessions", "cluster-sessions", "cluster-jobs", "vz", "dependency-caches", "cluster-stages",
					"image-pins", "vm-images", "rootfs-cache", "pipelines", "services":
				case "lost+found":
					var child unix.Stat_t
					if err := unix.Fstatat(fd, name, &child, unix.AT_SYMLINK_NOFOLLOW); err != nil {
						return err
					}
					mount, err := mountRoot(fd)
					if err != nil {
						return err
					}
					if !mount || child.Mode&unix.S_IFMT != unix.S_IFDIR || child.Uid != st.Uid {
						return fmt.Errorf("unexpected lost+found in state directory %s", path)
					}
				default:
					return fmt.Errorf("refusing to chmod non-dedicated state root %s (contains %s)", path, name)
				}
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
		}
	}
	if st.Mode&07777 == 0700 {
		return nil
	}
	return f.Chmod(0700)
}
