package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/procman"
	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/sys/unix"
)

const imageMount = "/run/basalt-workload"

const mergedImage = "/run/basalt-merged"
const imageData = "/var/lib/basalt-image"

func mountImage(writable bool) (*rpc.GuestImage, error) {
	if _, err := os.Stat("/dev/vdb"); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(imageMount, 0700); err != nil {
		return nil, err
	}
	if err := unix.Mount("/dev/vdb", imageMount, "ext4", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV, ""); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(imageMount, "config.json"))
	if err != nil {
		return nil, err
	}
	cfg := new(rpc.GuestImage)
	if err = json.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	if writable {
		for _, dir := range []string{imageData, filepath.Join(imageData, "work"), mergedImage} {
			if err := os.MkdirAll(dir, 0700); err != nil {
				return nil, err
			}
		}
		lower := filepath.Join(imageMount, "rootfs")
		rootInfo, err := os.Stat(lower)
		if err != nil {
			return nil, err
		}
		upper := filepath.Join(imageData, "upper")
		if err = os.Mkdir(upper, rootInfo.Mode().Perm()); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		opts := "lowerdir=" + lower + ",upperdir=" + filepath.Join(imageData, "upper") + ",workdir=" + filepath.Join(imageData, "work")
		if err := unix.Mount("overlay", mergedImage, "overlay", unix.MS_NOSUID|unix.MS_NODEV, opts); err != nil {
			return nil, fmt.Errorf("mount writable OCI root: %w", err)
		}
	}
	return cfg, nil
}

// Enter an immutable workload filesystem in this invocation's private mount
// namespace. The guest service, its configuration and init remain on the boot disk.
func runImageCommand(raw string, image bool) error {
	runtime.LockOSThread()
	var request rpc.StageCommand
	if err := json.Unmarshal([]byte(raw), &request); err != nil {
		return err
	}
	if err := request.Validate(); err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		return errors.New("guest image setup requires the guest agent")
	}
	if err := unix.Mount("", "/", "", unix.MS_PRIVATE|unix.MS_REC, ""); err != nil {
		return err
	}
	var p *policy.Policy
	if raw := os.Getenv("BASALT_HELPER_POLICY"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return err
		}
	}
	installing := os.Getenv("BASALT_PACKAGE_INSTALL") == "1"
	var isolated []string
	root := "/"
	if image {
		root = filepath.Join(imageMount, "rootfs")
		if os.Getenv("BASALT_IMAGE_WRITABLE") == "1" {
			root = mergedImage
		}
		targets := []string{"/workspace", "/home/sandbox", "/tmp"}
		if installing && os.Getenv("BASALT_INSTALL_CACHE_DISK") == "1" {
			targets = append(targets, "/cache")
		}
		for _, target := range targets {
			if installing {
				flags := uintptr(unix.MS_NOSUID | unix.MS_NODEV)
				opts := "mode=0555,size=4k"
				if target == "/tmp" {
					opts = "mode=1777,size=64m"
				} else {
					flags |= unix.MS_RDONLY | unix.MS_NOEXEC
				}
				if err := mountImagePath(root, target, "tmpfs", "tmpfs", flags, opts); err != nil {
					return err
				}
				isolated = append(isolated, target)
				continue
			}
			if err := mountImagePath(root, target, target, "", unix.MS_BIND, ""); err != nil {
				return err
			}
		}
		if err := mountImagePath(root, "/proc", "proc", "proc", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
			return err
		}
		if p != nil && len(p.Secrets) > 0 {
			trust := filepath.Dir(policy.GuestCA)
			if err := mountImagePath(root, trust, trust, "", unix.MS_BIND, ""); err != nil {
				return err
			}
			if err := mountImagePath(root, trust, "", "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV, ""); err != nil {
				return err
			}
		}
		dev := filepath.Join(root, "dev")
		if err := mountImagePath(root, "/dev", "tmpfs", "tmpfs", unix.MS_NOSUID, "mode=0755"); err != nil {
			return err
		}
		for _, name := range []string{"null", "zero", "full", "random", "urandom", "tty"} {
			dst := filepath.Join(dev, name)
			f, err := os.Create(dst)
			if err != nil {
				return err
			}
			f.Close()
			if err = unix.Mount("/dev/"+name, dst, "", unix.MS_BIND, ""); err != nil {
				return err
			}
		}
		for fd, name := range []string{"stdin", "stdout", "stderr"} {
			if err := os.Symlink(fmt.Sprintf("/proc/self/fd/%d", fd), filepath.Join(dev, name)); err != nil {
				return err
			}
		}
		shm := filepath.Join(dev, "shm")
		if err := os.Mkdir(shm, 0755); err != nil {
			return err
		}
		if err := unix.Mount("tmpfs", shm, "tmpfs", unix.MS_NODEV|unix.MS_NOSUID|unix.MS_NOEXEC, "mode=1777,size=64m"); err != nil {
			return err
		}
		if err := os.Symlink("/proc/self/fd", filepath.Join(dev, "fd")); err != nil {
			return err
		}
	}
	if !image {
		if err := unix.Mount("proc", "/proc", "proc", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
			return err
		}
	}
	if target := request.WorkspaceAt; !installing && target != "" && target != rpc.Workspace {
		if err := bindGuestDir(root, target, "/", strings.TrimPrefix(rpc.Workspace, "/"), !image, 0); err != nil {
			return err
		}
	}
	if !installing {
		if err := mountGuestCaches(root, image, request.WorkspaceAt); err != nil {
			return err
		}
	}
	if err := unix.Chroot(root); err != nil {
		return err
	}
	if err := os.Chdir("/"); err != nil {
		return err
	}
	if err := policy.MaskProc(); err != nil {
		return err
	}
	if p != nil {
		var writableDirs []string
		if !image {
			writableDirs = append(writableDirs, "/var/tmp")
		}
		var caches []rpc.GuestCache
		if raw := os.Getenv("BASALT_HELPER_CACHES"); raw != "" {
			if err := json.Unmarshal([]byte(raw), &caches); err != nil {
				return err
			}
			for _, c := range caches {
				writableDirs = append(writableDirs, "/cache/"+c.Tool)
			}
		}
		masks := *p
		alias := request.WorkspaceAt
		if installing {
			alias = ""
			masks.DenyRead = nil
			for _, name := range p.DenyRead {
				hidden := slices.ContainsFunc(isolated, func(dir string) bool {
					return strings.HasPrefix(name, dir+"/")
				})
				if !hidden {
					masks.DenyRead = append(masks.DenyRead, name)
				}
			}
		}
		if err := masks.ValidateMasks(!image || os.Getenv("BASALT_IMAGE_WRITABLE") == "1", alias, writableDirs); err != nil {
			return err
		}
		if err := policy.MaskReadPaths(masks.DenyRead, alias); err != nil {
			return err
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	if os.Getenv("BASALT_PACKAGE_INSTALL") == "1" {
		return installPackages(request)
	}
	if err := unix.Setgroups([]int{}); err != nil {
		return err
	}
	if err := unix.Setresgid(userID, userID, userID); err != nil {
		return err
	}
	if err := unix.Setresuid(userID, userID, userID); err != nil {
		return err
	}
	if err := policy.RestrictSyscalls(); err != nil {
		return err
	}
	if err := os.Chdir(request.WorkingDir); err != nil {
		return err
	}
	resident := os.Getenv("BASALT_PROCESS_INIT") == "1"
	var ready *os.File
	if resident {
		var err error
		ready, err = procman.InitReadyFile()
		if err != nil {
			return err
		}
		defer ready.Close()
	}
	os.Clearenv()
	for _, kv := range request.Env {
		k, v, _ := strings.Cut(kv, "=")
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	program, err := exec.LookPath(request.Args[0])
	if err != nil {
		return fmt.Errorf("image executable: %w", err)
	}
	if resident {
		return procman.RunAsInit(program, request.Args, os.Environ(), ready)
	}
	return unix.Exec(program, request.Args, os.Environ())
}

// Pin mount destinations below the workload root. A writable OCI root may
// contain tenant-created symlinks when an invocation starts.
func mountImagePath(root, target, source, kind string, flags uintptr, data string) error {
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	dest, err := unix.Openat2(fd, strings.TrimPrefix(target, "/"), &unix.OpenHow{Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return err
	}
	defer unix.Close(dest)
	return unix.Mount(source, fmt.Sprintf("/proc/self/fd/%d", dest), kind, flags, data)
}
