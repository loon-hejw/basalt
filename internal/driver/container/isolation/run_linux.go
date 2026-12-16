// Package isolation launches a workload in private Linux user, mount, PID and network namespaces.
package isolation

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/userns"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/policy"
	"golang.org/x/sys/unix"
)

const Command = "__sandbox_init"

type Config struct {
	WorkspaceParent, WorkspaceRelative string
	ProcessHandle                      bool
	Resident                           bool
	ProcessFiles                       []*os.File `json:"-"`
	ProcessCaches                      []cachemount.Mount
	ProcessPolicy                      *policy.Policy
	WritableLayer                      string
	PreparedRoot                       string
	ProcessLimit                       uint64
	StackLandlock                      bool
	CacheMounts                        []cachemount.Lease
	DenyRead                           []string
	CAFile                             string
	OutputLimit                        int
	Probe                              bool
	BundleRoot                         string
	ImageRoot                          string
	ImageLayers                        []string
	WorkspaceTarget                    string
	Workspace                          string
	Home                               string
	Temp                               string
	WorkingDir                         string
	ProxySocket                        string
	ProxyBinary                        string

	Env, Args  []string
	Scratch    string
	CDIDevices []string
}

func Run(ctx context.Context, c Config, group *os.File, stdin io.Reader, stdout, stderr io.Writer) (process.Result, error) {
	if err := safefs.WorkspaceTarget(c.WorkspaceTarget); err != nil {
		return process.Result{}, err
	}
	if os.Geteuid() == 0 && c.WritableLayer != "" {
		// On XFS/ext4 a child user namespace cannot chown a copied-up inode
		// belonging to another image UID. The manager mounts the overlay with the
		// original image owners in its own private mount namespace.
		type result struct {
			out process.Result
			err error
		}
		done := make(chan result, 1)
		go func() {
			runtime.LockOSThread() // exiting this goroutine discards its private mount namespace
			out, err := withManagedOverlay(ctx, c, group, stdin, stdout, stderr)
			done <- result{out, err}
		}()
		r := <-done
		return r.out, r.err
	}
	return launch(ctx, c, group, stdin, stdout, stderr)
}

func withManagedOverlay(ctx context.Context, c Config, group *os.File, stdin io.Reader, stdout, stderr io.Writer) (process.Result, error) {
	var out process.Result
	if err := unix.Unshare(unix.CLONE_FS | unix.CLONE_NEWNS); err != nil {
		return out, err
	}
	if err := unix.Mount("", "/", "", unix.MS_PRIVATE|unix.MS_REC, ""); err != nil {
		return out, err
	}
	root, err := os.MkdirTemp("", "basalt-merged-")
	if err != nil {
		return out, err
	}
	defer os.Remove(root)
	if len(c.ImageLayers) != 0 {
		ns, mapErr := userns.Mapping(userns.SandboxMap(os.Geteuid()), userns.SandboxMap(os.Getegid()), userns.TaskUID, userns.TaskUID)
		if mapErr != nil {
			return out, mapErr
		}
		defer ns.Close()
		err = image.MountLowers(c.ImageLayers, filepath.Join(c.WritableLayer, "upper"), filepath.Join(c.WritableLayer, "work"), root, ns, true)
	} else {
		err = mountOverlay(c.ImageRoot, c.WritableLayer, root)
	}
	if err != nil {
		return out, err
	}
	defer unix.Unmount(root, unix.MNT_DETACH)
	dirs := []string{"/dev", "/proc", "/run", "/home/sandbox", "/tmp", "/workspace"}
	if c.WorkspaceTarget != "" {
		dirs = append(dirs, c.WorkspaceTarget)
	}
	for _, cache := range c.CacheMounts {
		dirs = append(dirs, cache.Target())
	}
	for _, dir := range dirs {
		if _, err = mountPoint(root, dir, true); err != nil {
			return out, err
		}
	}
	c.PreparedRoot = root
	return launch(ctx, c, group, stdin, stdout, stderr)
}

func launch(ctx context.Context, c Config, group *os.File, stdin io.Reader, stdout, stderr io.Writer) (process.Result, error) {
	scratch, err := os.MkdirTemp("", "basalt-root-")
	if err != nil {
		return process.Result{}, err
	}
	defer os.RemoveAll(scratch)
	c.Scratch = scratch
	config, err := json.Marshal(c)
	if err != nil {
		return process.Result{}, err
	}
	workspace, err := safefs.OpenPhysicalDirectory(c.Workspace)
	if err != nil {
		return process.Result{}, err
	}
	defer workspace.Close()
	cmd := exec.CommandContext(ctx, "/proc/self/exe", Command)
	cmd.ExtraFiles = append([]*os.File{workspace}, c.ProcessFiles...)
	cmd.Env = []string{"BASALT_SANDBOX_INIT=" + string(config)}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:                 unix.CLONE_NEWUSER | unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWIPC | unix.CLONE_NEWUTS | unix.CLONE_NEWNET | unix.CLONE_NEWCGROUP,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 1000, HostID: os.Geteuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 1000, HostID: os.Getegid(), Size: 1}},
		GidMappingsEnableSetgroups: false, Setsid: true, Pdeathsig: syscall.SIGKILL,
		AmbientCaps: []uintptr{unix.CAP_SYS_ADMIN, unix.CAP_SYS_CHROOT, unix.CAP_NET_ADMIN, unix.CAP_SETPCAP, unix.CAP_DAC_OVERRIDE},
	}
	if c.WritableLayer != "" && os.Geteuid() == 0 {
		// Cache materialization applies this same mapping before the immutable
		// lower is published, so copy-up can preserve OCI owners and modes.
		cmd.SysProcAttr.UidMappings = userns.SandboxMap(os.Geteuid())
		cmd.SysProcAttr.GidMappings = userns.SandboxMap(os.Getegid())
	}
	if group != nil {
		cmd.SysProcAttr.UseCgroupFD = true
		cmd.SysProcAttr.CgroupFD = int(group.Fd())
	}
	// Linux delivers Pdeathsig when the creating thread exits. Keep that
	// thread alive until Run has reaped the namespace init process.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	res, err := process.RunLimited(ctx, cmd, c.OutputLimit)
	if err != nil {
		return res, fmt.Errorf("start user namespace (kernel user namespaces and mount support required): %w", err)
	}
	return res, nil
}
