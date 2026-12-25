//go:build linux

package desktopvm

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
)

type vmData struct {
	cmd     *exec.Cmd
	qmpPath string
	cid     uint32
}

type Backend struct {
	driver.MemRegistry[vmData]
	cfg Config
}

func New(cfg Config) *Backend {
	return &Backend{MemRegistry: driver.NewMemRegistry[vmData](driver.DesktopVM, Capabilities()), cfg: cfg.withDefaults()}
}

func (b *Backend) Doctor(_ context.Context) error {
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return fmt.Errorf("desktopvm requires /dev/kvm: %w", err)
	}
	if _, err := exec.LookPath(b.cfg.QEMUBinary); err != nil {
		return fmt.Errorf("desktopvm requires %s: %w", b.cfg.QEMUBinary, err)
	}
	if b.cfg.BaseImagePath == "" {
		return errors.New("desktopvm requires a configured Windows golden qcow2 BaseImagePath")
	}
	if _, err := os.Stat(b.cfg.BaseImagePath); err != nil {
		return fmt.Errorf("desktopvm base image missing: %w", err)
	}
	return nil
}

func cidForID(sandboxID string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(sandboxID))
	if cid := h.Sum32() & 0x7fffffff; cid >= 100 {
		return cid
	} else {
		return cid + 100
	}
}

func (b *Backend) Create(ctx context.Context, spec driver.Spec) (driver.Instance, error) {
	spec, err := b.PrepareSpec(spec)
	if err != nil {
		return driver.Instance{}, err
	}
	dir := instanceDir(b.cfg.StateDir, spec.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return driver.Instance{}, err
	}
	overlay := filepath.Join(dir, "disk.qcow2")
	if out, err := exec.CommandContext(ctx, b.cfg.QEMUImgBinary, "create", "-f", "qcow2", "-b", b.cfg.BaseImagePath, "-F", "qcow2", overlay).CombinedOutput(); err != nil {
		return driver.Instance{}, fmt.Errorf("create qcow2 overlay: %v (%s)", err, string(out))
	}
	raw, err := os.ReadFile(b.cfg.OVMFVarsTemplate)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "OVMF_VARS.fd"), raw, 0600)
	}
	if err != nil {
		return driver.Instance{}, fmt.Errorf("copy OVMF vars: %w", err)
	}
	return b.Put(spec, "kvm-windows", dir, vmData{qmpPath: filepath.Join(dir, "qmp.sock"), cid: cidForID(spec.ID)}), nil
}

func (b *Backend) Start(_ context.Context, sandboxID string) error {
	h, err := b.Get(sandboxID)
	if err != nil {
		return err
	}
	args, err := BuildQEMUArgs(b.cfg, LaunchParams{
		ID: sandboxID, OverlayDisk: filepath.Join(h.Dir, "disk.qcow2"), OVMFVarsCopy: filepath.Join(h.Dir, "OVMF_VARS.fd"),
		QMPSocketPath: h.Data.qmpPath, VsockCID: h.Data.cid, CPUs: int(h.Inst.Spec.CPUs), MemoryMiB: h.Inst.Spec.MemoryMiB, NetPolicy: h.Inst.Spec.Network,
	})
	if err != nil {
		return err
	}
	cmd := exec.Command(b.cfg.QEMUBinary, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	b.WithLock(func() { h.Data.cmd = cmd; h.Inst.State = taskstate.Running })
	return nil
}

func (b *Backend) Stop(ctx context.Context, sandboxID string) error {
	h, err := b.Get(sandboxID)
	if err != nil {
		return err
	}
	if conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", h.Data.qmpPath); err == nil {
		if qmp, err := NewQMPClient(ctx, conn); err == nil {
			_ = qmp.Quit(ctx)
			_ = qmp.Close()
		} else {
			_ = conn.Close()
		}
	}
	if h.Data.cmd != nil && h.Data.cmd.Process != nil {
		_ = syscall.Kill(-h.Data.cmd.Process.Pid, syscall.SIGKILL)
		_, _ = h.Data.cmd.Process.Wait()
	}
	b.WithLock(func() { h.Inst.State = taskstate.Stopped })
	return nil
}

func (b *Backend) Remove(ctx context.Context, sandboxID string, _ bool) error {
	_ = b.Stop(ctx, sandboxID)
	if dir := b.Delete(sandboxID); dir != "" {
		return os.RemoveAll(dir)
	}
	return nil
}

func (b *Backend) Call(_ context.Context, sandboxID string, req rpc.Request) (rpc.Result, error) {
	if err := req.ValidateTool(); err != nil {
		return rpc.Result{}, err
	}
	h, err := b.Get(sandboxID)
	if err != nil {
		return rpc.Result{}, err
	}
	return rpc.Result{}, fmt.Errorf("desktopvm vsock CID %d guest RPC transport not yet connected (guest agent required)", h.Data.cid)
}
