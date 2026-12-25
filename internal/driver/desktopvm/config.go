package desktopvm

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"

	"github.com/hejw/basalt/internal/driver"
)

type Config struct {
	QEMUBinary, QEMUImgBinary, OVMFCodePath, OVMFVarsTemplate, BaseImagePath, StateDir string
	DefaultCPUs, DefaultMemoryMiB                                                      int
	EnableVGPU                                                                         bool
}

func (c Config) withDefaults() Config {
	c.QEMUBinary = cmp.Or(c.QEMUBinary, "qemu-system-x86_64")
	c.QEMUImgBinary = cmp.Or(c.QEMUImgBinary, "qemu-img")
	c.OVMFCodePath = cmp.Or(c.OVMFCodePath, "/usr/share/OVMF/OVMF_CODE.fd")
	c.OVMFVarsTemplate = cmp.Or(c.OVMFVarsTemplate, "/usr/share/OVMF/OVMF_VARS.fd")
	if c.DefaultCPUs <= 0 {
		c.DefaultCPUs = 4
	}
	if c.DefaultMemoryMiB <= 0 {
		c.DefaultMemoryMiB = 4096
	}
	return c
}

type LaunchParams struct {
	ID, OverlayDisk, OVMFVarsCopy, QMPSocketPath, TapDevice string
	VsockCID                                                uint32
	CPUs, MemoryMiB                                         int
	NetPolicy                                               driver.NetworkPolicy
}

func BuildQEMUArgs(cfg Config, p LaunchParams) ([]string, error) {
	cfg = cfg.withDefaults()
	if p.ID == "" || p.OverlayDisk == "" || p.QMPSocketPath == "" || p.VsockCID < 3 {
		return nil, errors.New("invalid desktopvm launch parameters")
	}
	cpus, mem := p.CPUs, p.MemoryMiB
	if cpus <= 0 {
		cpus = cfg.DefaultCPUs
	}
	if mem <= 0 {
		mem = cfg.DefaultMemoryMiB
	}
	args := []string{
		"-name", "basalt-win-" + p.ID, "-machine", "q35,accel=kvm,usb=off",
		"-cpu", "host,hv_relaxed,hv_spinlocks=0x1fff,hv_vapic,hv_time",
		"-smp", strconv.Itoa(cpus), "-m", strconv.Itoa(mem),
		"-nodefaults", "-no-user-config", "-display", "none", "-device", "virtio-vga",
		"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", cfg.OVMFCodePath),
		"-drive", fmt.Sprintf("if=pflash,format=raw,file=%s", p.OVMFVarsCopy),
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=virtio,cache=writeback,discard=unmap", p.OverlayDisk),
		"-device", fmt.Sprintf("vhost-vsock-pci,guest-cid=%d", p.VsockCID),
		"-device", "virtio-rng-pci",
		"-qmp", fmt.Sprintf("unix:%s,server=on,wait=off", p.QMPSocketPath),
		"-sandbox", "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny",
	}
	if p.NetPolicy == driver.NetEgress && p.TapDevice != "" {
		return append(args, "-netdev", fmt.Sprintf("tap,id=net0,ifname=%s,script=no,downscript=no", p.TapDevice), "-device", "virtio-net-pci,netdev=net0"), nil
	}
	return append(args, "-nic", "none"), nil
}

func Capabilities() driver.Capabilities {
	return driver.Capabilities{
		Modes: []driver.Mode{driver.ModeSession}, Networks: []driver.NetworkPolicy{driver.NetNone, driver.NetEgress},
		SupportsColdMigrate: true, KernelIsolation: true,
	}
}

func instanceDir(stateDir, id string) string { return filepath.Join(stateDir, "instances", id) }
