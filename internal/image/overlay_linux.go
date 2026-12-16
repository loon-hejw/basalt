package image

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/userns"
	"golang.org/x/sys/unix"
)

// MountOverlay mounts an overlay at merged, layering upper (writable) over the
// ordered lowers (top first, base last), using work as scratch space.
func MountOverlay(lowers []string, upper, work, merged string) error {
	opts := buildOverlayOptions(lowers, upper, work)
	if err := syscall.Mount("overlay", merged, "overlay", 0, opts); err != nil {
		return fmt.Errorf("mount overlay at %s: %w", merged, err)
	}
	return nil
}

// UnmountOverlay unmounts the overlay filesystem at merged.
func UnmountOverlay(merged string) error {
	if err := syscall.Unmount(merged, 0); err != nil {
		return fmt.Errorf("unmount overlay at %s: %w", merged, err)
	}
	return nil
}

// MountLowers mounts an OverlayFS over the top-first list. An idmapped lower
// is attached briefly beneath a private manager-owned directory. OverlayFS
// takes its own mount references before those temporary mounts are detached.
func MountLowers(lowers []string, upper, work, merged string, ns *os.File, userXattr bool) error {
	var mapped []string
	if ns != nil {
		if len(lowers) > os.Getpagesize()/len("/proc/self/fd/0:") {
			return fmt.Errorf("too many mapped image layers for the kernel mount data page: %w", unix.E2BIG)
		}
		dir, err := os.MkdirTemp("", "basalt-lowers-")
		if err != nil {
			return err
		}
		defer os.Remove(dir)
		for i, lower := range lowers {
			fd, err := unix.OpenTree(unix.AT_FDCWD, lower, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_SYMLINK_NOFOLLOW)
			if err != nil {
				return fmt.Errorf("clone image lower: %w", err)
			}
			defer unix.Close(fd)
			attr := unix.MountAttr{Attr_set: unix.MOUNT_ATTR_IDMAP | unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV, Userns_fd: uint64(ns.Fd())}
			if err = unix.MountSetattr(fd, "", unix.AT_EMPTY_PATH, &attr); err != nil {
				return fmt.Errorf("map image lower: %w", err)
			}
			target := filepath.Join(dir, strconv.Itoa(i))
			if err := os.Mkdir(target, 0700); err != nil {
				return err
			}
			defer os.Remove(target)
			if err := unix.MoveMount(fd, "", unix.AT_FDCWD, target, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
				return fmt.Errorf("attach image lower: %w", err)
			}
			defer unix.Unmount(target, unix.MNT_DETACH)
			mapped = append(mapped, fmt.Sprintf("/proc/self/fd/%d", fd))
		}
		lowers = mapped
	}
	opts := buildOverlayOptions(lowers, upper, work)
	if userXattr {
		opts += ",userxattr,index=off,metacopy=off,redirect_dir=nofollow"
	}
	if len(opts) >= os.Getpagesize() {
		return fmt.Errorf("overlay options exceed the kernel mount data page: %w", unix.E2BIG)
	}
	var flags uintptr
	if ns != nil || userXattr {
		flags = unix.MS_NOSUID | unix.MS_NODEV
	}
	if err := unix.Mount("overlay", merged, "overlay", flags, opts); err != nil {
		return fmt.Errorf("mount image layers: %w", err)
	}
	return nil
}

const ProbeCommand = "__image_overlay_probe"
const probeUnsupported = 77

// RunLayerProbe runs only in a new, private mount namespace. It consumes
// host-created mountpoints and never starts an image command.
func RunLayerProbe(args []string) error {
	if len(args) < 3 || args[0] != "ephemeral" && args[0] != "plain" && args[0] != "mapped" {
		return errors.New("invalid image mount probe")
	}
	runtime.LockOSThread()
	if err := unix.Unshare(unix.CLONE_FS | unix.CLONE_NEWNS); err != nil {
		if UnsupportedOverlay(err) {
			os.Exit(probeUnsupported)
		}
		return err
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return err
	}
	var ns *os.File
	if args[0] == "mapped" {
		ns = os.NewFile(3, "image mapping")
		defer ns.Close()
	}
	dir := args[1]
	if args[0] == "ephemeral" {
		// Read-only sessions put their private copy-up data on a tmpfs
		// owned by the sandbox user namespace.
		if err := unix.Mount("tmpfs", dir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0700"); err != nil {
			return err
		}
	}
	for _, name := range []string{"upper", "work", "merged"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			return err
		}
	}
	err := MountLowers(args[2:], filepath.Join(dir, "upper"), filepath.Join(dir, "work"), filepath.Join(dir, "merged"), ns, true)
	if UnsupportedOverlay(err) {
		os.Exit(probeUnsupported)
	}
	return err
}

func (s *Store) probeSandboxLowers(ctx context.Context, lowers []string, writable bool) (bool, error) {
	dir, err := os.MkdirTemp(filepath.Join(s.Root, "layers"), ".mount-")
	if err != nil {
		return false, err
	}
	defer filetree.RemoveTree(dir)
	mode := "plain"
	var ns *os.File
	attr := &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if writable && os.Geteuid() == 0 {
		ns, err = userns.Mapping(userns.SandboxMap(os.Geteuid()), userns.SandboxMap(os.Getegid()), userns.TaskUID, userns.TaskUID)
		if UnsupportedOverlay(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		defer ns.Close()
		mode = "mapped"
	} else {
		if !writable {
			mode = "ephemeral"
		}
		attr.Cloneflags |= unix.CLONE_NEWUSER
		attr.UidMappings = []syscall.SysProcIDMap{{ContainerID: 1000, HostID: os.Geteuid(), Size: 1}}
		attr.GidMappings = []syscall.SysProcIDMap{{ContainerID: 1000, HostID: os.Getegid(), Size: 1}}
		attr.GidMappingsEnableSetgroups = false
		attr.AmbientCaps = []uintptr{unix.CAP_SYS_ADMIN, unix.CAP_DAC_OVERRIDE}
	}
	cmd := exec.CommandContext(ctx, "/proc/self/exe", append([]string{ProbeCommand, mode, dir}, lowers...)...)
	cmd.SysProcAttr, cmd.Env = attr, []string{}
	if ns != nil {
		cmd.ExtraFiles = []*os.File{ns}
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == probeUnsupported || UnsupportedOverlay(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("probe image layers: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return true, nil
}
