//go:build ignore

// Standalone macOS/arm64 evaluation probe built in a temporary Go module.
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

type result struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Data     []byte `json:"data"`
	Error    string `json:"error"`
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func call(client *http.Client, req string) (result, error) {
	var r result
	resp, err := client.Post("http://guest/call", "application/json", strings.NewReader(req))
	if err != nil {
		return r, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return r, fmt.Errorf("guest HTTP status %s", resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&r); err != nil {
		return r, err
	}
	if r.Error != "" || r.ExitCode != 0 {
		return r, fmt.Errorf("guest exit %d: %s", r.ExitCode, r.Error)
	}
	return r, nil
}

func configure(kernel string, disks []string, consoleIn, consoleOut *os.File) (*vz.VirtualMachine, error) {
	loader := must(vz.NewLinuxBootLoader(kernel, vz.WithCommandLine("console=hvc0 root=/dev/vda rw rootwait reboot=k panic=1 init=/usr/local/bin/basalt-guest random.trust_cpu=on")))
	cfg := must(vz.NewVirtualMachineConfiguration(loader, 2, 512<<20))
	var devices []vz.StorageDeviceConfiguration
	for i, disk := range disks {
		devices = append(devices, must(vz.NewVirtioBlockDeviceConfiguration(must(vz.NewDiskImageStorageDeviceAttachment(disk, i > 0)))))
	}
	cfg.SetStorageDevicesVirtualMachineConfiguration(devices)
	cfg.SetSocketDevicesVirtualMachineConfiguration([]vz.SocketDeviceConfiguration{must(vz.NewVirtioSocketDeviceConfiguration())})
	cfg.SetEntropyDevicesVirtualMachineConfiguration([]*vz.VirtioEntropyDeviceConfiguration{must(vz.NewVirtioEntropyDeviceConfiguration())})
	cfg.SetSerialPortsVirtualMachineConfiguration([]*vz.VirtioConsoleDeviceSerialPortConfiguration{
		must(vz.NewVirtioConsoleDeviceSerialPortConfiguration(must(vz.NewFileHandleSerialPortAttachment(consoleIn, consoleOut)))),
	})
	if valid, err := cfg.Validate(); err != nil || !valid {
		return nil, fmt.Errorf("invalid VZ configuration: %v", err)
	}
	return vz.NewVirtualMachine(cfg)
}

func run() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = r.(error)
		}
	}()
	hold := flag.Duration("hold", 0, "time to keep the OCI workload ready for host RSS sampling")
	stopWait := flag.Duration("stop-wait", 5*time.Second, "time to wait for guest-initiated VZ shutdown after disk sync")
	checkPersisted := flag.Bool("check-persisted", false, "require the workspace marker from a previous boot")
	flag.Parse()
	if flag.NArg() != 4 {
		return fmt.Errorf("usage: vz-probe [-hold 1s] KERNEL WRITABLE_PID1_EXT4 READ_ONLY_OCI_EXT4 CONSOLE_LOG")
	}
	serial := must(os.Create(flag.Arg(3)))
	defer serial.Close()
	in := must(os.Open(os.DevNull))
	defer in.Close()
	start := time.Now()
	vm := must(configure(flag.Arg(0), flag.Args()[1:3], in, serial))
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
		DialContext:       func(context.Context, string, string) (net.Conn, error) { return vm.SocketDevices()[0].Connect(7000) },
	}}
	for {
		if ready, err := call(client, `{"op":"health"}`); err == nil && ready.Stdout == "ready:oci" {
			break
		} else if time.Since(start) > 20*time.Second {
			return fmt.Errorf("OCI readiness timeout, see %s, last reply %+v, error %v", flag.Arg(3), ready, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	fmt.Printf("ready_ms=%d\n", time.Since(start).Milliseconds())
	rel := must(call(client, `{"op":"exec","args":["cat","/etc/alpine-release"]}`))
	fmt.Printf("workload_ms=%d alpine=%s\n", time.Since(start).Milliseconds(), strings.TrimSpace(rel.Stdout))
	if *checkPersisted {
		if r, err := call(client, `{"op":"read","path":"vz-probe"}`); err != nil || !bytes.Equal(r.Data, []byte("value")) {
			return fmt.Errorf("read marker from previous boot: %+v, %v", r, err)
		}
		fmt.Println("persisted_ok")
	}
	must(call(client, `{"op":"write","path":"vz-probe","data":"dmFsdWU="}`))
	if r, err := call(client, `{"op":"read","path":"vz-probe"}`); err != nil || !bytes.Equal(r.Data, []byte("value")) {
		return fmt.Errorf("workspace readback %+v, error %v", r, err)
	}
	limits := must(call(client, `{"op":"exec","args":["sh","-c","nproc && head -1 /proc/meminfo && id -u"]}`))
	fmt.Printf("workspace_ok limits=%q\n", limits.Stdout)
	time.Sleep(*hold)
	must(call(client, `{"op":"shutdown"}`))
	for deadline := time.Now().Add(*stopWait); vm.State() != vz.VirtualMachineStateStopped; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			return fmt.Errorf("guest acknowledged sync but VZ remained %s after %s", vm.State(), *stopWait)
		}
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
