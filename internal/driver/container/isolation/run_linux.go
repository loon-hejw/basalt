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
	ProcessHandle, Resident            bool
	ProcessFiles                       []*os.File `json:"-"`
	ProcessCaches                      []cachemount.Mount
	ProcessPolicy                      *policy.Policy
	WritableLayer, PreparedRoot        string
	ProcessLimit                       uint64
	StackLandlock, Probe               bool
	CacheMounts                        []cachemount.Lease
	DenyRead                           []string
	CAFile, BundleRoot, ImageRoot      string
	OutputLimit                        int
	ImageLayers                        []string
	WorkspaceTarget, Workspace         string
	Home, Temp, WorkingDir             string
	ProxySocket, ProxyBinary           string
	Env, Args                          []string
	Scratch                            string
	CDIDevices                         []string
}

func selfCommand(ctx context.Context, arg, envKey string, payload any, group *os.File, attr *syscall.SysProcAttr, extra ...*os.File) (*exec.Cmd, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "/proc/self/exe", arg)
	cmd.Env = []string{envKey + "=" + string(raw)}
	cmd.ExtraFiles = extra
	if attr != nil {
		if group != nil {
			attr.UseCgroupFD, attr.CgroupFD = true, int(group.Fd())
		}
		cmd.SysProcAttr = attr
	}
	return cmd, nil
}

func Run(ctx context.Context, c Config, group *os.File, stdin io.Reader, stdout, stderr io.Writer) (process.Result, error) {
	if err := safefs.WorkspaceTarget(c.WorkspaceTarget); err != nil {
		return process.Result{}, err
	}
	if os.Geteuid() == 0 && c.WritableLayer != "" {
		type result struct {
			out process.Result
			err error
		}
		done := make(chan result, 1)
		go func() {
			runtime.LockOSThread()
			out, err := withManagedOverlay(ctx, c, group, stdin, stdout, stderr)
			done <- result{out, err}
		}()
		r := <-done
		return r.out, r.err
	}
	return launch(ctx, c, group, stdin, stdout, stderr)
}

func withManagedOverlay(ctx context.Context, c Config, group *os.File, stdin io.Reader, stdout, stderr io.Writer) (out process.Result, err error) {
	if err = unix.Unshare(unix.CLONE_FS | unix.CLONE_NEWNS); err != nil {
		return out, err
	}
	if err = unix.Mount("", "/", "", unix.MS_PRIVATE|unix.MS_REC, ""); err != nil {
		return out, err
	}
	root, err := os.MkdirTemp("", "basalt-merged-")
	if err != nil {
		return out, err
	}
	defer os.Remove(root)
	var ns *os.File
	lowers := c.ImageLayers
	if len(lowers) != 0 {
		if ns, err = userns.Mapping(userns.SandboxMap(os.Geteuid()), userns.SandboxMap(os.Getegid()), userns.TaskUID, userns.TaskUID); err != nil {
			return out, err
		}
		defer ns.Close()
	} else {
		lowers = []string{c.ImageRoot}
	}
	if err = image.MountLowers(lowers, filepath.Join(c.WritableLayer, "upper"), filepath.Join(c.WritableLayer, "work"), root, ns, true); err != nil {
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
	workspace, err := safefs.OpenPhysicalDirectory(c.Workspace)
	if err != nil {
		return process.Result{}, err
	}
	defer workspace.Close()
	attr := &syscall.SysProcAttr{
		Cloneflags:                 unix.CLONE_NEWUSER | unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWIPC | unix.CLONE_NEWUTS | unix.CLONE_NEWNET | unix.CLONE_NEWCGROUP,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 1000, HostID: os.Geteuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 1000, HostID: os.Getegid(), Size: 1}},
		GidMappingsEnableSetgroups: false, Setsid: true, Pdeathsig: syscall.SIGKILL,
		AmbientCaps: []uintptr{unix.CAP_SYS_ADMIN, unix.CAP_SYS_CHROOT, unix.CAP_NET_ADMIN, unix.CAP_SETPCAP, unix.CAP_DAC_OVERRIDE},
	}
	if c.WritableLayer != "" && os.Geteuid() == 0 {
		attr.UidMappings, attr.GidMappings = userns.SandboxMap(os.Geteuid()), userns.SandboxMap(os.Getegid())
	}
	cmd, err := selfCommand(ctx, Command, "BASALT_SANDBOX_INIT", c, group, attr, append([]*os.File{workspace}, c.ProcessFiles...)...)
	if err != nil {
		return process.Result{}, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	res, err := process.RunLimited(ctx, cmd, c.OutputLimit)
	if err != nil {
		return res, fmt.Errorf("start user namespace (kernel user namespaces and mount support required): %w", err)
	}
	return res, nil
}
