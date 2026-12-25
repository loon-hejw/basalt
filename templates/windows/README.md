# Windows Desktop Sandbox Golden Image (`desktopvm`)

Builds a hardened Windows 11 / Windows Server golden `qcow2` image for `basalt` `desktopvm` (QEMU/KVM + OVMF + VirtIO-vsock + Warm Pool).

## Prerequisites
1. Licensed Windows 11 Enterprise / Windows Server ISO (provided by operator).
2. `virtio-win.iso` (Red Hat VirtIO drivers including `viostor`, `NetKVM`, `viosock`, `qxldod`).
3. Cross-compiled Windows guest agent:
   ```sh
   CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o basalt-guest-windows.exe ./cmd/basalt-guest-windows
   ```

## Architecture
- **Isolation**: Non-root QEMU/KVM with `-sandbox on`, CoW `qcow2` overlay per session, `-nic none` (or isolated TAP to host `egress` proxy).
- **Control Plane**: `basalt-guest-windows.exe` runs as a Windows Service exposing `internal/rpc` (`exec`, `read`, `write`, `gui_screenshot`, `gui_pointer`, `gui_keyboard`, `gui_ui_tree`) strictly over `viosock` / loopback.
- **Human-in-the-loop**: TightVNC + `websockify/noVNC` bound strictly to `127.0.0.1:6080` and exposed only through `basalt`'s authenticated `Preview` gateway.
- **Fast Startup**: Attach the golden image to a `basalt` Warm Pool (`pool.go`) so desktop claims return in `< 1.5s`.
