# basalt

**English** · [中文](README.zh-CN.md)

basalt is a Go runtime for AI sandboxes and Linux containers. Use `basalt sandbox` to give an agent a workspace where it can run code and edit files across calls. Use `basalt run` to keep a Linux service running with its own filesystem, network and volumes.

## Choose a runtime

| Use case | CLI | Workload | Host requirements |
| --- | --- | --- | --- |
| Run agent code on Linux | `sandbox --driver container` | Bundled Linux tools or a host-architecture OCI image | Linux user namespaces and cgroup v2 |
| Give each agent its own Linux kernel | `sandbox --driver microvm` | Firecracker boot template with an optional OCI workload image, memory snapshots, checkpoints & rollouts | Linux with KVM and a configured storage profile |
| Run agent tools locally on a Mac | `sandbox --driver native` | macOS tools from the offline bundle (plus experimental Apple Virtualization `vz` helper) | Apple Silicon macOS with Seatbelt |
| Run GUI / mobile agents | `sandbox --driver desktopvm` / `android` | Linux/Windows desktop VMs (`basalt-gui-agent`, `basalt-guest-windows`) and Android mobile sandboxes | Host virtualization / Android runtime and template images |
| Run a long-lived Linux service | `run` | Linux OCI image, named volumes, bridge / `macvlan` / `host` networking and published ports | Linux with root access, user namespaces, cgroup v2 and OverlayFS |

## Run Python in a sandbox

The Linux offline bundle includes Python. Unpack the `amd64` or `arm64` archive for your CPU into a writable directory. The sandbox process needs permission to traverse its parent directories. [Linux bundle setup](sandbox/README.md#linux-离线发行包) · [Apple Silicon setup](sandbox/README.md#在-apple-silicon-mac-运行)

Run the example from the directory containing `basalt` and `runtime/`. Use a root shell or an account allowed to create user namespaces. For the latter, point `BASALT_CGROUP_ROOT` at a writable, empty cgroup subtree with the `pids` controller delegated to that account.

```sh
sandbox_id=$(./basalt sandbox --driver container create)
./basalt sandbox --driver container exec "$sandbox_id" -- python -c 'print(6 * 7)'
./basalt sandbox --driver container rm -f "$sandbox_id"
```

Python prints `42`. You can use the same ID for more calls before the final command removes the session and its private files. Use a named workspace to publish project files for another session. [Sharing workspaces](sandbox/README.md#在多个-ai-会话之间保存项目文件)

## Run an Alpine container

Run this example from the repository root on Linux with Go 1.25+, Make and access to Docker Hub for the initial pull. For `basalt exec` on a restricted container, the host needs `nsenter` and a statically linked CLI. The `make build-native` command below builds that CLI on Linux. Check that `sysctl -n fs.suid_dumpable` prints `0` or `2` on the host.

```sh
make build-native
sudo ./bin/native/basalt pull alpine:latest
container_id=$(sudo ./bin/native/basalt run -d --name basalt-demo --network none --image alpine:latest -- sleep 300)
sudo ./bin/native/basalt exec "$container_id" -- cat /etc/alpine-release
sudo ./bin/native/basalt stop "$container_id"
sudo ./bin/native/basalt rm "$container_id"
```

`run -d` prints the container ID. `exec` uses that ID to print the Alpine release, then `stop` and `rm` clean up the container. For a networked service, the default bridge supports `-p HOST_PORT:CONTAINER_PORT` and requires `iptables`. Use `-v` for a named volume or host directory.

Restricted classic services reserve a separate block of 65,536 IDs from both `/etc/subuid` and `/etc/subgid` for each container. Delegate ranges to `root` or `basalt` outside the sandbox image range 100000–165535. Named volumes use idmapped mounts so independently mapped services can share data. For legacy services using host UID 65534, stop the service and migrate or export its private upper layer and volume ownership before recreating it. Existing task data is retained on a migration error.

Restricted named volumes use a reserved 65,536-ID backing range in addition to each service range. The store and volume management directories require mode 0700. Stop every consumer of a legacy volume, then run `basalt volume migrate NAME`. Migration verifies and copies data, clears file privilege bits and capabilities, and keeps the original under `volumes/.retired/`. For the historical nobody layout, confirm the mapping using `--legacy-nobody`. A volume binds to one privilege class on first use.

## Files, permissions and network access

- **Classic job workspaces.** For classic Linux jobs launched by root, use a root-owned workspace. Its parent and the task directory must also be root-owned and private (for example, mode `0700`). Use paths without symlinks and place the task directory outside the workspace where other users cannot rename any component of its path. If the command finishes on time, the job publishes its changes after successful cleanup, even if the command returned `124` or cleanup crossed the job deadline. A job timeout or caller cancellation discards the changes.
- **Writable OCI roots.** Add `--writable-root` at creation to give a Linux `container` or `microvm` sandbox its own OverlayFS upper layer. Ordinary commands run as UID 1000 and follow the image’s file permissions. On a node configured for guest package installation, also pass `--allow-package-install` to enable `sandbox install` in that microVM. [Guest setup and package installation](sandbox/README.md#可写-oci-根盘与磁盘配额)
- **Process and disk limits.** New Linux user-namespace workloads default to 512 processes and threads combined. Classic services drop capabilities and apply a seccomp allowlist to both the initial command and `exec`. Cluster `container` sessions and jobs default to an 8 GiB hard disk limit and require workers with XFS project quotas enabled and enforced. [Quota setup](sandbox/README.md#可写-oci-根盘与磁盘配额)
- **Outbound traffic.** Sandboxes start offline. Use `--policy policy.yaml` with `allow_domains` to allow HTTP(S) to listed domains. The host proxy can add credentials to matching requests while keeping the secret on the host. [Policy and credential configuration](sandbox/POLICY.md)

## Connect agents and CI

- **MCP and SDKs.** Connect an agent to a local session over stdio, or point the Python or TypeScript SDK at the HTTPS controller to create sessions, execute commands and exchange files. [Local MCP setup](sandbox/README.md#普通用户运行原生进程沙箱) · [Cluster and remote MCP](sandbox/README.md#cluster) · [SDK examples](sdk/README.md)
- **Warm pools.** The controller can keep template instances ready for a claim. Across five warm Firecracker claims on Linux arm64, P95 was **57.5 ms** from request to runnable and **352.1 ms** from request to first command completion. [Pool configuration](sandbox/README.md#预热池和模板认领) · [Benchmark conditions and cold-start results](sandbox/README.md#linux-启动延迟基线)
- **CI pipelines.** `basalt pipeline run` executes YAML stages in a shared workspace and streams their logs. Stages can run locally or on cluster workers. [Go build and test walkthrough](examples/go-ci/README.md) · [Python](examples/python-ci/pipeline.yaml) · [Node.js](examples/node-ci/pipeline.yaml) · [Java](examples/java-ci/pipeline.yaml) · [Dependency caches](sandbox/README.md#依赖缓存)

## How images run

On Linux, image import and pull prepare read-only OverlayFS layers keyed by DiffID. Classic services and container sandboxes mount those layers with their own UID/GID mappings and private writes. Existing images and filesystems that need the materialized root tree can still use it. A Firecracker VM boots a trusted guest and attaches the OCI filesystem as a separate disk. Stopping the VM preserves its disk. Starting it boots a new kernel and userspace.

Image pulls and imports allow up to 4 GiB and 250,000 entries per layer by default. On the host or worker, set `BASALT_IMAGE_LAYER_MAX_BYTES` (in bytes, up to 1 PiB) and `BASALT_IMAGE_LAYER_MAX_ENTRIES` to positive integers to change these limits. The byte limit applies to both the uncompressed tar stream and the sum of logical file sizes. The entry limit applies to both tar members and distinct filesystem paths, including implicit parent directories.

In 50 Linux arm64 trials with a 1 GiB image, first creation through command completion after import took **28.04 ms P50** and **92.25 ms P95**. Including import, P50 was **1,059.55 ms**. [Measurement conditions and raw samples](docs/plans/2026-12-02-phase2-implementation.md)

Linux container and Firecracker sessions support background processes, reconnectable PTYs, memory snapshots (`pause`/`resume`), `checkpoint`/`rewind`/memory `fork`, cross-node rollout cloning, authenticated browser/CDP previews (`basalt-router`), and multimodal templates (`code-interpreter`, `browser`, `desktop`, `windows`, `android`). Use `basalt exec -it` to open a terminal in a classic container. The remote CLI, local Unix daemon (`Client.local`), and Python/TypeScript SDKs (`BrowserSession`, `DesktopClient`, `MobileClient`, `RolloutPool`) share the same controller API. [SDK examples](sdk/README.md) · [HTTP and WebSocket contract](docs/openapi.yaml)

Kubernetes and cloud-native integration includes `basalt-k8s-controller`, `containerd-shim-basalt-v2` / `basalt-microvm-oci`, and `basalt-net-bridge` (a virtual K8s network node bridging external LBs with cluster CNI/Service planes). [Architecture and design docs](docs/README.md) · [Sandbox & cluster guide](sandbox/README.md)

## License

basalt is licensed under the [Apache License, Version 2.0](LICENSE). Offline bundles include the project license and third-party notices in `licenses/`.
