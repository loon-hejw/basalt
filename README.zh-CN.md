# basalt

[English](README.md) · **中文**

basalt 是用 Go 编写的 AI 沙箱与 Linux 容器运行时。用 `basalt sandbox` 给智能体分配工作区，让它在多次调用间运行代码、读写文件。用 `basalt run` 运行常驻 Linux 服务，为服务配置独立的文件系统、网络和数据卷。

## 选择运行方式

| 用途 | 命令入口 | 运行内容 | 宿主要求 |
| --- | --- | --- | --- |
| 在 Linux 上运行智能体代码 | `sandbox --driver container` | 离线包中的 Linux 工具，或与宿主架构匹配的 OCI 镜像 | Linux 用户命名空间、cgroup v2 |
| 为每个智能体提供独立的 Linux 内核 | `sandbox --driver microvm` | Firecracker 启动模板，支持 OCI 工作负载盘、内存快照、检查点回退与跨节点 Rollout | 支持 KVM 的 Linux、已配置的存储 profile |
| 在 Mac 本机运行智能体工具 | `sandbox --driver native` | 离线包中的 macOS 工具（另含 Apple Virtualization `vz` 辅助程序） | 支持 Seatbelt 的 Apple Silicon Mac |
| 运行桌面与移动端 GUI 智能体 | `sandbox --driver desktopvm` / `android` | Linux/Windows 桌面虚拟机（`basalt-gui-agent`、`basalt-guest-windows`）与 Android 沙箱 | 对应虚拟化/Android 运行环境与模板镜像 |
| 运行常驻 Linux 服务 | `run` | Linux OCI 镜像，支持命名卷、bridge / `macvlan` / `host` 网络和端口映射 | Linux 宿主 root 权限、用户命名空间、cgroup v2、OverlayFS |

## 在沙箱里运行 Python

Linux 离线包自带 Python。选择与 CPU 架构匹配的 `amd64` 或 `arm64` 归档，解压到可写目录。沙箱进程需要对路径中的各级父目录有执行（穿越）权限。 [Linux 离线包说明](sandbox/README.md#linux-离线发行包) · [Apple Silicon Mac 使用说明](sandbox/README.md#在-apple-silicon-mac-运行)

在包含 `basalt` 和 `runtime/` 的目录中执行以下命令。可以使用 root shell。普通用户需要有创建用户命名空间的权限，并将 `BASALT_CGROUP_ROOT` 指向已委派 `pids` 控制器的可写空 cgroup 子树。

```sh
sandbox_id=$(./basalt sandbox --driver container create)
./basalt sandbox --driver container exec "$sandbox_id" -- python -c 'print(6 * 7)'
./basalt sandbox --driver container rm -f "$sandbox_id"
```

Python 会输出 `42`。在执行最后一条命令前，可以用同一个 ID 继续调用工具。最后一条命令会删除会话及其私有文件。若要将项目文件交给下一次会话，可使用命名工作区并发布改动。 [跨会话共享工作区](sandbox/README.md#在多个-ai-会话之间保存项目文件)

## 运行 Alpine 容器

在 Linux 上进入仓库根目录，使用 Go 1.25+ 和 Make 构建 CLI。首次拉取镜像需要访问 Docker Hub。对受限容器使用 `basalt exec` 时，宿主需要安装 `nsenter` 并使用静态链接的 CLI。下例的 `make build-native` 会生成所需的 CLI。运行 `sysctl -n fs.suid_dumpable` 检查宿主设置，输出须为 `0` 或 `2`。

```sh
make build-native
sudo ./bin/native/basalt pull alpine:latest
container_id=$(sudo ./bin/native/basalt run -d --name basalt-demo --network none --image alpine:latest -- sleep 300)
sudo ./bin/native/basalt exec "$container_id" -- cat /etc/alpine-release
sudo ./bin/native/basalt stop "$container_id"
sudo ./bin/native/basalt rm "$container_id"
```

`run -d` 输出容器 ID。`exec` 用这个 ID 在容器内读取 Alpine 版本，随后 `stop` 和 `rm` 停止并删除容器。需要对外提供服务时，可使用默认的 bridge 网络和 `-p 宿主端口:容器端口` 映射端口，宿主需安装 `iptables`。使用 `-v` 可以挂载命名卷或宿主目录。

每个受限服务容器从 `/etc/subuid` 和 `/etc/subgid` 各保留一段 65,536 个 ID 的独立范围。宿主需为 `root` 或 `basalt` 委派范围，并避开沙箱镜像使用的 100000–165535。命名卷通过 idmapped mount 在各容器中呈现正确的文件所有者。使用旧版宿主 UID 65534 的服务，须先停机，迁移或导出私有 upper 层与命名卷中的数据和文件属主，再重新创建容器。

受限命名卷在每个服务的 ID 段之外另保留一个 65,536 ID 的宿主段。状态根和卷管理目录使用 0700。停用旧卷的所有使用者后，运行 `basalt volume migrate NAME`。迁移校验并复制数据，清除文件特权位和 capabilities，原卷保留在 `volumes/.retired/`。旧 nobody 布局需使用 `--legacy-nobody` 明确映射。首次挂载决定卷的受限或特权类别。

## 文件、权限与网络

- **经典容器作业的工作区。** 由 root 启动的经典 Linux 作业要求工作区归 root 所有。工作区的父目录和任务目录也须归 root 所有，且仅限 root 访问（例如权限 `0700`）。两条路径都不能经过符号链接。将任务目录放在工作区之外，并确保其他用户无法重命名它或它的上级目录。命令按时退出后，只要清理成功，作业就会发布改动，即使命令主动返回 `124` 或清理结束时已过作业时限。作业超时或调用方取消时，丢弃本次改动。
- **可写 OCI 根盘。** 创建 Linux `container` 或 `microvm` 沙箱时加上 `--writable-root`，每个实例都有自己的 OverlayFS 可写层。普通命令以 UID 1000 运行，能写哪些目录取决于镜像内的文件权限。如果节点已配置客机软件包安装功能，创建微虚拟机时再加上 `--allow-package-install`，即可通过 `sandbox install` 安装系统软件包。 [客机配置与软件包安装](sandbox/README.md#可写-oci-根盘与磁盘配额)
- **进程和磁盘限额。** 新建的 Linux 用户命名空间任务默认将进程与线程总数限制为 512。经典容器服务会清除 capabilities，并对初始命令和 `exec` 应用 seccomp 白名单。集群新建的 `container` 会话与作业默认有 8 GiB 磁盘硬限额，需要在启用并强制执行 XFS 项目配额的 worker 上运行。 [磁盘配额配置](sandbox/README.md#可写-oci-根盘与磁盘配额)
- **网络出口。** 沙箱默认断网。可用 `--policy policy.yaml` 和 `allow_domains` 放行指定域名的 HTTP(S) 流量。宿主代理可为匹配的请求注入凭据，密钥保存在宿主。 [出口策略与凭据配置](sandbox/POLICY.md)

## 接入智能体和 CI

- **MCP 与 SDK。** 智能体可通过标准输入输出（stdio）连接本地沙箱。Python 和 TypeScript SDK 可通过 HTTPS 控制面创建会话、执行命令和传输文件。 [本地 MCP 配置](sandbox/README.md#普通用户运行原生进程沙箱) · [集群与远程 MCP](sandbox/README.md#cluster) · [SDK 示例](sdk/README.md)
- **预热池。** 控制面可提前启动模板实例，供请求到达时认领。在 Linux arm64 节点的 5 次 Firecracker 预热命中测试中，从提交请求到实例可执行的 P95 为 **57.5 毫秒**，从同一请求到首条命令完成的 P95 为 **352.1 毫秒**。 [预热池配置](sandbox/README.md#预热池和模板认领) · [测试条件与冷启动数据](sandbox/README.md#linux-启动延迟基线)
- **CI 流水线。** `basalt pipeline run` 按 YAML 中的顺序执行各阶段，共享工作区并流式输出日志。可在本机或集群 worker 上运行。 [Go 构建与测试示例](examples/go-ci/README.md) · [Python](examples/python-ci/pipeline.yaml) · [Node.js](examples/node-ci/pipeline.yaml) · [Java](examples/java-ci/pipeline.yaml) · [依赖缓存](sandbox/README.md#依赖缓存)

## 镜像如何运行

Linux 上导入和拉取镜像时，basalt 按 DiffID 准备只读 OverlayFS 层。经典容器服务与容器沙箱各自映射 UID/GID，并将写入保存在实例私有层。旧镜像及需要物化的文件系统可继续使用已合并的根文件树。Firecracker 从可信模板启动客机，将 OCI 文件系统作为独立磁盘挂载。停机时保留磁盘，下次启动时重新引导内核和用户空间。

拉取或导入镜像时，每层默认最多 4 GiB、250,000 个条目。在宿主或 Worker 上设置正整数环境变量 `BASALT_IMAGE_LAYER_MAX_BYTES`（按字节，最大 1 PiB）和 `BASALT_IMAGE_LAYER_MAX_ENTRIES` 即可调整。解压后的 tar 流和文件逻辑大小总和分别受同一字节上限约束。tar 成员数和实际展开的不同路径数也分别受条目上限约束，包括解包时自动创建的父目录。

在 Linux arm64 节点的 50 轮 1 GiB 镜像测试中，导入后首次创建至命令完成的 **P50 为 28.04 ms，P95 为 92.25 ms**。包含导入的完整冷启动 P50 为 **1,059.55 ms**。[计时条件与原始样本](docs/plans/2026-12-02-phase2-implementation.md)

Linux 容器和 Firecracker 会话支持后台进程、可重连 PTY、内存快照（`pause`/`resume`）、`checkpoint`/`rewind`/内存 `fork`、跨节点 Rollout 批量克隆、经认证的浏览器与 CDP 预览（`basalt-router`）以及多模态模板（`code-interpreter`、`browser`、`desktop`、`windows`、`android`）。经典容器可用 `basalt exec -it` 打开终端。远程 CLI、本地 Unix 守护连接（`Client.local`）以及 Python/TypeScript SDK（`BrowserSession`、`DesktopClient`、`MobileClient`、`RolloutPool`）共用同一套控制面 API。[SDK 示例](sdk/README.md) · [HTTP 与 WebSocket 契约](docs/openapi.yaml)

Kubernetes 与云原生集成已包含 `basalt-k8s-controller`、`containerd-shim-basalt-v2` / `basalt-microvm-oci` 以及通用虚拟 K8s 网络节点 `basalt-net-bridge`（连接外部 LB 与集群 CNI/Service 平面）。[架构与设计文档索引](docs/README.md) · [沙箱与集群使用说明](sandbox/README.md)

## 许可

basalt 采用 [Apache 许可证 2.0](LICENSE)。离线发行包的 `licenses/` 目录包含项目许可证和第三方许可声明。
