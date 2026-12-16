//go:build darwin && arm64 && cgo

package main

import (
	"errors"
	"fmt"
	"net"
	"os"

	"github.com/Code-Hex/vz/v3"
	"github.com/hejw/basalt/internal/driver/microvm"
)

type machine struct {
	vm     *vz.VirtualMachine
	device *vz.VirtioSocketDevice
	done   chan error
}

func (m *machine) Dial(port uint32) (net.Conn, error)       { return m.device.Connect(port) }
func (m *machine) Listen(port uint32) (net.Listener, error) { return m.device.Listen(port) }
func (m *machine) Done() <-chan error                       { return m.done }
func (m *machine) Close() error {
	if m.vm.State() == vz.VirtualMachineStateStopped {
		return nil
	}
	return m.vm.Stop()
}

func launch(config microvm.VZBoot) (microvm.VZMachine, error) {
	loader, err := vz.NewLinuxBootLoader(config.Kernel, vz.WithCommandLine(config.Args))
	if err != nil {
		return nil, err
	}
	cfg, err := vz.NewVirtualMachineConfiguration(loader, uint(config.CPUs), uint64(config.MemoryMiB)<<20)
	if err != nil {
		return nil, err
	}
	var disks []vz.StorageDeviceConfiguration
	for i, path := range config.Disks {
		a, err := vz.NewDiskImageStorageDeviceAttachment(path, i > 0)
		if err != nil {
			return nil, err
		}
		d, err := vz.NewVirtioBlockDeviceConfiguration(a)
		if err != nil {
			return nil, err
		}
		disks = append(disks, d)
	}
	cfg.SetStorageDevicesVirtualMachineConfiguration(disks)
	sock, err := vz.NewVirtioSocketDeviceConfiguration()
	if err != nil {
		return nil, err
	}
	cfg.SetSocketDevicesVirtualMachineConfiguration([]vz.SocketDeviceConfiguration{sock})
	e, err := vz.NewVirtioEntropyDeviceConfiguration()
	if err != nil {
		return nil, err
	}
	cfg.SetEntropyDevicesVirtualMachineConfiguration([]*vz.VirtioEntropyDeviceConfiguration{e})
	console, err := vz.NewFileHandleSerialPortAttachment(os.Stdin, os.Stderr)
	if err != nil {
		return nil, err
	}
	port, err := vz.NewVirtioConsoleDeviceSerialPortConfiguration(console)
	if err != nil {
		return nil, err
	}
	cfg.SetSerialPortsVirtualMachineConfiguration([]*vz.VirtioConsoleDeviceSerialPortConfiguration{port})
	if ok, err := cfg.Validate(); !ok || err != nil {
		return nil, fmt.Errorf("invalid VZ machine configuration: %v", err)
	}
	vm, err := vz.NewVirtualMachine(cfg)
	if err != nil {
		return nil, err
	}
	if err := vm.Start(); err != nil {
		return nil, err
	}
	m := &machine{vm: vm, device: vm.SocketDevices()[0], done: make(chan error, 1)}
	go func() {
		for state := range vm.StateChangedNotify() {
			switch state {
			case vz.VirtualMachineStateStopped:
				close(m.done)
				return
			case vz.VirtualMachineStateError:
				m.done <- errors.New("VZ machine faulted")
				close(m.done)
				return
			}
		}
	}()
	return m, nil
}

func main() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "usage: basalt-vz-helper CONFIG STATE_ROOT SANDBOX SOCKET_DIR")
		os.Exit(2)
	}
	ready := os.NewFile(3, "supervisor-ready")
	err := microvm.SuperviseVZ(os.Args[1], os.Args[2], os.Args[3], os.Args[4], ready, launch)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
