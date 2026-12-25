package desktopvm

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/driver"
)

func TestQMPHandshakeAndHardwareKeyEvent(t *testing.T) {
	cConn, sConn := net.Pipe()
	defer cConn.Close()
	defer sConn.Close()
	var cmds []string
	go func() {
		_, _ = io.WriteString(sConn, `{"QMP":{"version":{"qemu":{"major":9}},"capabilities":[]}}`+"\n")
		for br := bufio.NewReader(sConn); ; {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			var req map[string]any
			_ = json.Unmarshal([]byte(line), &req)
			cmds = append(cmds, req["execute"].(string))
			_, _ = io.WriteString(sConn, `{"event":"RESUME","timestamp":{"seconds":1}}`+"\n"+`{"return":{}}`+"\n")
		}
	}()
	qmp, err := NewQMPClient(context.Background(), cConn)
	if err != nil {
		t.Fatalf("NewQMPClient: %v", err)
	}
	if err := qmp.SendKey(context.Background(), "ret", true); err != nil {
		t.Fatalf("SendKey: %v", err)
	}
	if err := qmp.Quit(context.Background()); err != nil {
		t.Fatalf("Quit: %v", err)
	}
	if !slices.Equal(cmds, []string{"qmp_capabilities", "input-send-event", "quit"}) {
		t.Fatalf("unexpected QMP command sequence: %v", cmds)
	}
}

func TestBuildQEMUArgsHardeningAndDriverValidate(t *testing.T) {
	args, err := BuildQEMUArgs(Config{BaseImagePath: "/images/win11.qcow2"}, LaunchParams{
		ID: "sb-win-1", OverlayDisk: "/var/lib/basalt/disk.qcow2", OVMFVarsCopy: "/var/lib/basalt/OVMF_VARS.fd",
		QMPSocketPath: "/var/lib/basalt/qmp.sock", VsockCID: 1042, CPUs: 4, MemoryMiB: 8192, NetPolicy: driver.NetNone,
	})
	if err != nil {
		t.Fatalf("BuildQEMUArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, mustContain := range []string{"-display none", "-nic none", "vhost-vsock-pci,guest-cid=1042", "-sandbox on", "virtio-rng-pci"} {
		if !strings.Contains(joined, mustContain) {
			t.Fatalf("missing required hardened flag %q in %s", mustContain, joined)
		}
	}
	if err := driver.Validate(driver.DesktopVM, Capabilities(), driver.Spec{Driver: driver.DesktopVM, Mode: driver.ModeSession, Network: driver.NetNone, CPUs: 4, MemoryMiB: 4096}); err != nil {
		t.Fatalf("driver.Validate desktopvm failed: %v", err)
	}
}
