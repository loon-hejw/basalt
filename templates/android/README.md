# Android Mobile Sandbox Template (`android`)

Provides isolated Android environments for Mobile Use Agents and automated App testing:

- **ARM64 High-Density Mode (recommended)**: Runs AOSP/Redroid OCI images on ARM64 Linux workers with per-sandbox `/dev/binderfs/basalt-<id>` isolation, OverlayFS layer sharing, cgroup v2 quotas, and host `egress` proxy.
- **KVM Isolation Mode**: Runs Cuttlefish/QEMU Android VMs on x86_64 or when strict per-sandbox guest kernel isolation is required.
- **Security**: `adbd` is bound strictly to loopback/vsock inside the sandbox; live screen streaming (`scrcpy-server` / WebSocket) is exposed only via `basalt`'s authenticated `Preview` gateway on port `8000`.
