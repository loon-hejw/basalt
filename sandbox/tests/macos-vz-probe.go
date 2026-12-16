//go:build ignore

// This standalone macOS/arm64 evaluation probe is built in a temporary Go
// module. See the macOS microVM decision record for signing and disk preparation.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Code-Hex/vz/v3"
)

const agentPort = 7000

type result struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Data     []byte `json:"data"`
	Error    string `json:"error"`
}

func call(client *http.Client, request string) (result, error) {
	var r result
	response, err := client.Post("http://guest/call", "application/json", strings.NewReader(request))
	if err != nil {
		return r, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return r, fmt.Errorf("guest HTTP status %s", response.Status)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 65536)).Decode(&r); err != nil {
		return r, err
	}
	if r.Error != "" || r.ExitCode != 0 {
		return r, fmt.Errorf("guest exit %d: %s", r.ExitCode, r.Error)
	}
	return r, nil
}

func configure(kernel string, disks []string, consoleIn, consoleOut *os.File) (*vz.VirtualMachine, error) {
	loader, err := vz.NewLinuxBootLoader(kernel, vz.WithCommandLine("console=hvc0 root=/dev/vda rw rootwait reboot=k panic=1 init=/usr/local/bin/basalt-guest random.trust_cpu=on"))
	if err != nil {
		return nil, err
	}
	cfg, err := vz.NewVirtualMachineConfiguration(loader, 2, 512<<20)
	if err != nil {
		return nil, err
	}
	var devices []vz.StorageDeviceConfiguration
	for i, disk := range disks {
		image, err := vz.NewDiskImageStorageDeviceAttachment(disk, i > 0)
		if err != nil {
			return nil, err
		}
		drive, err := vz.NewVirtioBlockDeviceConfiguration(image)
		if err != nil {
			return nil, err
		}
		devices = append(devices, drive)
	}
	cfg.SetStorageDevicesVirtualMachineConfiguration(devices)
	socket, err := vz.NewVirtioSocketDeviceConfiguration()
	if err != nil {
		return nil, err
	}
	cfg.SetSocketDevicesVirtualMachineConfiguration([]vz.SocketDeviceConfiguration{socket})
	entropy, err := vz.NewVirtioEntropyDeviceConfiguration()
	if err != nil {
		return nil, err
	}
	cfg.SetEntropyDevicesVirtualMachineConfiguration([]*vz.VirtioEntropyDeviceConfiguration{entropy})
	attachment, err := vz.NewFileHandleSerialPortAttachment(consoleIn, consoleOut)
	if err != nil {
		return nil, err
	}
	port, err := vz.NewVirtioConsoleDeviceSerialPortConfiguration(attachment)
	if err != nil {
		return nil, err
	}
	cfg.SetSerialPortsVirtualMachineConfiguration([]*vz.VirtioConsoleDeviceSerialPortConfiguration{port})
	if valid, err := cfg.Validate(); err != nil || !valid {
		return nil, fmt.Errorf("invalid VZ configuration: %v", err)
	}
	return vz.NewVirtualMachine(cfg)
}

func run() error {
	hold := flag.Duration("hold", 0, "time to keep the OCI workload ready for host RSS sampling")
	stopWait := flag.Duration("stop-wait", 5*time.Second, "time to wait for guest-initiated VZ shutdown after disk sync")
	checkPersisted := flag.Bool("check-persisted", false, "require the workspace marker from a previous boot")
	flag.Parse()
	if flag.NArg() != 4 {
		return fmt.Errorf("usage: vz-probe [-hold 1s] KERNEL WRITABLE_PID1_EXT4 READ_ONLY_OCI_EXT4 CONSOLE_LOG")
	}
	serial, err := os.Create(flag.Arg(3))
	if err != nil {
		return err
	}
	defer serial.Close()
	in, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer in.Close()
	start := time.Now()
	vm, err := configure(flag.Arg(0), flag.Args()[1:3], in, serial)
	if err != nil {
		return err
	}
	if err := vm.Start(); err != nil {
		return err
	}
	defer func() {
		if vm.State() != vz.VirtualMachineStateStopped {
			_ = vm.Stop()
		}
	}()
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return vm.SocketDevices()[0].Connect(agentPort)
		},
	}}
	for {
		ready, err := call(client, `{"op":"health"}`)
		if err == nil && ready.Stdout == "ready:oci" {
			break
		}
		if time.Since(start) > 20*time.Second {
			return fmt.Errorf("OCI readiness timeout, see %s, last reply %+v, error %v", flag.Arg(3), ready, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	fmt.Printf("ready_ms=%d\n", time.Since(start).Milliseconds())
	rel, err := call(client, `{"op":"exec","args":["cat","/etc/alpine-release"]}`)
	if err != nil {
		return err
	}
	fmt.Printf("workload_ms=%d alpine=%s\n", time.Since(start).Milliseconds(), strings.TrimSpace(rel.Stdout))
	if *checkPersisted {
		r, err := call(client, `{"op":"read","path":"vz-probe"}`)
		if err != nil || !bytes.Equal(r.Data, []byte("value")) {
			return fmt.Errorf("read marker from previous boot: %+v, %v", r, err)
		}
		fmt.Println("persisted_ok")
	}
	if _, err := call(client, `{"op":"write","path":"vz-probe","data":"dmFsdWU="}`); err != nil {
		return err
	}
	read, err := call(client, `{"op":"read","path":"vz-probe"}`)
	if err != nil || !bytes.Equal(read.Data, []byte("value")) {
		return fmt.Errorf("workspace readback %+v, error %v", read, err)
	}
	limits, err := call(client, `{"op":"exec","args":["sh","-c","nproc && head -1 /proc/meminfo && id -u"]}`)
	if err != nil {
		return err
	}
	fmt.Printf("workspace_ok limits=%q\n", limits.Stdout)
	time.Sleep(*hold)
	if _, err := call(client, `{"op":"shutdown"}`); err != nil {
		return err
	}
	deadline := time.Now().Add(*stopWait)
	for vm.State() != vz.VirtualMachineStateStopped {
		if time.Now().After(deadline) {
			return fmt.Errorf("guest acknowledged sync but VZ remained %s after %s", vm.State(), *stopWait)
		}
		time.Sleep(10 * time.Millisecond)
	}
	fmt.Println("shutdown_ok")
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
