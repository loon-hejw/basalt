# Phase 2 实施与验收

Phase 2 面向 Linux 用户命名空间容器和 Firecracker 会话。两个后端都要能启动后台 Web 服务，从客户端断开并重连终端，再从浏览器访问该服务。经典容器另以 `basalt run --policy` 和 `basalt exec -it` 验收。Rootless 常驻服务属于 Phase 3。[长期路线图](../specs/2026-12-02-phase2-to-phase4-roadmap-design.md)

| 里程碑 | 合入顺序 | 公开入口 |
| --- | --- | --- |
| 2.1 镜像层 | 与进程管理并行 | 镜像导入和拉取、经典容器、OCI 沙箱创建、镜像 GC |
| 2.2 交互进程 | 先完成进程生命周期，再连接两个后端 | 进程 API、Python 和 TypeScript SDK、MCP、经典容器终端 |
| 2.3 服务策略与 Preview | 服务策略可先合入。Preview 依赖 2.2 的会话网络与清理顺序 | 本地服务策略、控制面预览入口、独立预览域 |
| 2.4 公共契约 | 从现有 API 建立清单，每次增加路由时同步规范 | OpenAPI 3.1、远程 CLI、SDK |

## 2.1 镜像导入、首次创建与回收

Linux 导入按已验证的 DiffID 准备可复用的只读 OverlayFS 层。从 OCI 元数据还原镜像中的属主、权限和删除标记，保留现有内容索引供 `image.View` 和 MicroVM ext4 构建使用。跨层硬链接、opaque 目录、同层删除后重新写入等情况都以最终可见文件树为准。经典容器和沙箱按各自的 UID/GID 映射挂载同一份数据，upper 和 work 由实例独占。通过实际挂载探测内核和底层文件系统的支持。[OCI 层格式](https://github.com/opencontainers/image-spec/blob/v1.1.0/layer.md) · [OverlayFS](https://docs.kernel.org/filesystems/overlayfs.html)

旧层、超出挂载限制的层栈，以及无法等价表示的有效镜像使用既有物化路径。摘要不符、解压超限和磁盘 I/O 错误直接报告。创建与 fork 在提交实例元数据前持有共享层锁。GC 持有独占锁，先汇总镜像清单及实例 pin，再删除最后一个引用已释放的数据。旧实例的 `image_root` 也参与回收判断。Linux 回归测试还确认单层重复导入复用同一原生目录，两个标签都能读回同一 DiffID，缺少层索引和原生目录的旧仓库可离线物化并读出原文件。

Linux arm64 验收将同一个两层 OCI 镜像分别用 OverlayFS 挂载和完整物化，逐项核对了文件内容、可见路径、普通权限、sticky 位、UID/GID、硬链接和符号链接，以及 whiteout、opaque 目录和目录替换。内核 6.8 上的 IDMAP lower 经临时挂载点交给 OverlayFS，内核取得引用后立即释放这些挂载点和文件描述符。[镜像层回归测试](../../internal/image/lower_linux_test.go)

端到端测试从临时 OCI registry 拉取两层镜像。两个经典容器在宿主的 service UID 分别为 262144 和 327680，容器内均读出镜像文件属主 `42:23`。第一个容器改写私有 upper 后，第二个仍读到原值。可写 OCI 沙箱和它的 fork 使用同一组只读层。删除标签并执行 GC 后，运行中、已停止及 fork 会话均保留数据，最后一个 fork 删除后，GC 回收了原生层和相应的归档文件树。使用 Linux root、静态 BusyBox 和支持 IDMAP 的 OverlayFS 节点运行 `sudo python3 sandbox/tests/oci-layers-e2e.py --binary ./basalt` 即可复验。[公开入口验收](../../sandbox/tests/oci-layers-e2e.py)

### 1 GiB 镜像的计时边界

在同一 Linux 节点上，每轮独占空镜像仓库，导入固定归档后，从第一次发起创建计时，到首条命令成功退出结束。**发布门槛为该区间 P50 小于 150 ms**。同时报告 P95、完整冷启动、失败数、导入期间与每个实例创建期间实际物化的字节。50 轮分别计时，沿用基准脚本的最近秩百分位。现有归档包含一个 1 GiB 普通文件，另用真正的多层 OCI 镜像验证层间语义。[基准脚本](../../sandbox/tests/startup_latency.py) · [原始样本](../../sandbox/tests/benchmarks/2026-12-01-linux-arm64.jsonl)

| Linux arm64 容器基线，50 轮 | P50（ms） | P95（ms） |
| --- | ---: | ---: |
| 仅导入 | 1,060.9 | 1,167.4 |
| 已导入，第一次创建至首条命令 | 518.6 | 569.7 |
| 含导入的完整冷启动 | 1,588.5 | 1,726.2 |
| 已创建过同一镜像，再次创建至首条命令 | 16.3 | 17.7 |

基线表第二行按每轮的 `cold_create.total_ms - cold_create.import_cli_ms` 计算。12 月 2 日在 Linux 6.8.0-151-generic arm64 上复测，50 轮的冷创建、再次创建、停止后重启和热执行共 200 次全部成功。首次创建至首条命令 P50 为 **28.04 ms**，通过 150 ms 门槛。[本次逐轮样本](../../sandbox/tests/benchmarks/2026-12-02-phase2-linux-arm64.jsonl)

| 12 月 2 日集成构建，50 轮 | P50（ms） | P95（ms） |
| --- | ---: | ---: |
| 仅导入 | 1,024.94 | 1,277.16 |
| 已导入，第一次创建至首条命令 | 28.04 | 92.25 |
| 含导入的完整冷启动 | 1,059.55 | 1,343.17 |
| 再次创建至首条命令 | 18.13 | 33.41 |
| 停止后重启至首条命令 | 11.96 | 19.02 |
| 热执行 | 7.58 | 11.08 |

每轮导入为镜像普通文件分配 1,075,662,848 字节，首次和再次创建增量均为 0 字节。采样按文件系统实际分配的 512 字节块计数，同一 inode 的硬链接只计一次，扫描时间从启动计时中扣除。[基准脚本](../../sandbox/tests/startup_latency.py)

两次归档都包含静态 BusyBox 和一个 1 GiB 普通零文件。12 月 1 日原归档的 SHA-256 为 `77964a62c11013378e9ce88d559b7eb08159b97040af9b1448e3f1bdac0a32a1`。本次使用原节点的静态 BusyBox 重新生成归档，SHA-256 为 `12df5f38b6d6d503b315826b2dbd7ef6ba5b7b005dca4ac42d542f81671f3dd1`，因此两次运行可比较相同规模的工作负载。按以下命令在测试节点复建并校验本次归档。

```sh
python3 sandbox/tests/oci-layers-e2e.py --large-fixture /var/tmp/basalt-1g.tgz
sudo python3 sandbox/tests/startup_latency.py --driver container --binary ./basalt \
  --archive /var/tmp/basalt-1g.tgz \
  --sha256 12df5f38b6d6d503b315826b2dbd7ef6ba5b7b005dca4ac42d542f81671f3dd1 \
  --iterations 50 --max-first-create-p50-ms 150
```

## 2.2 进程句柄与交互终端

每个运行中的会话拥有自己的进程管理器。Firecracker 在 Guest 的 `policy-workloads` cgroup 内启动进程。Linux 容器由会话 supervisor 持有根挂载、网络命名空间和出口代理，异步任务和 Preview 共享该会话的 loopback。经典容器的 `exec -it` 复用受限 exec 入口和 PTY 处理。宿主进程号仅供后端使用，客户端持有 `process_id`。

| 操作 | 客户端契约 |
| --- | --- |
| 启动、列举 | `POST`、`GET /v1/sandboxes/{id}/processes`。进程记录包含句柄、运行或退出状态，以及退出后的状态码 |
| 信号、窗口尺寸 | 通过进程资源的 `signal` 和 `resize` 子路径提交。交互操作沿用沙箱的执行权限 |
| 连接、重连 | WebSocket `attach?offset=N` 传递输入并按字节偏移返回输出。PTY 输出合并，普通进程保留 stdout/stderr 标识 |
| 读取输出 | 从指定偏移取有界输出。偏移早于保留范围时返回 `truncated` 和最早可读偏移，客户可据此继续 |

输出环形缓冲默认每进程 4 MiB，另设会话总预算。显式输出策略限制实时流和重放。断开 attach 只关闭连接，重新连接原句柄可继续读取。保留同步 `OpExec` 的超时和断连行为。Stop、删除和释放认领先关闭新进程准入，取消并回收进程及其缓存租约，然后等待宿主清理。磁盘 fork 遇到活跃后台进程返回 409。

Python 和 TypeScript 各在两个后端执行输入、resize、发送信号、主动断线、按偏移重连、获取退出状态和超窗截断。保持连接执行 Stop，再尝试用旧句柄连接。另以真实终端检查经典容器的前台进程组、终端尺寸和退出码。

## 2.3 服务策略与浏览器 Preview

常驻服务的策略作用于主进程及后来进入的 exec。创建前校验 CPU、内存、PID、环境、读取限制和网络模式。带策略的服务使用 `none` 或受控 `egress`。与策略冲突的 bridge、特权模式及后端无法兑现的硬限制在创建时返回错误。域名限制和凭据注入使用同一出口代理。验收分别通过主命令与后续 exec 观察同一组约束。

预览默认关闭。`allow_preview_ports` 与集群策略上限取交集，保留内部代理端口 3128。控制面逐次核验租户、归属人、运行状态、授权端口与 Worker 归属，再经 mTLS 转发。容器 Worker 在会话网络内连接 loopback，Firecracker 经 Guest vsock 连接 Guest loopback。

浏览器只在可信控制面通过 Bearer 或部署方的身份网关认证。用绑定浏览器、租户、归属人、沙箱、端口和有效期的短期票据换取预览域专属的 Secure、HttpOnly Cookie。每个沙箱端口独占一个 HTTPS 来源。控制面的路径入口跳转到该来源。网关校验 Host、执行速率限制、剥离控制面凭据并审计签发及访问结果。浏览器部署需配置预览域的 DNS 和 TLS。[浏览器同源模型](https://www.rfc-editor.org/rfc/rfc6454)

验收使用仅配置 Bearer 的控制面和真实浏览器加载后台服务及其子资源。分别验证第二名归属人、另一租户、过期票据、未授权端口和 3128 的拒绝行为，检查后端收到的请求头，并在释放认领后重新访问已打开的预览。

## 2.4 客户端、契约与升级

OpenAPI 3.1 描述公开 `/v1` 接口的实际方法、路径、权限、媒体类型、错误和幂等头。Stage 包含 OPTIONS 协商、PUT 同步、POST 执行及 GET 下载。MCP 按实际 HTTP transport 声明方法。WebSocket 记录握手和进程帧。由路由一致性测试在 CI 中核对规范及注册的方法和路径。[集群路由](../../internal/cluster/api.go) · [OpenAPI 3.1](https://spec.openapis.org/oas/v3.1.1.html)

远程 `basalt sandbox --server` 使用与现有 HTTPS 客户端一致的 TLS 与 Bearer 设置，覆盖 claim、release、fork、merge、ps、logs、preview。两个 SDK 的启动只提交一次，断线重连复用进程句柄与最后已读的偏移。MCP 暴露后台进程启停及输出读取。验收将 CLI、SDK 和 MCP 连到同一控制面，并以第二个身份验证归属隔离。

按控制面、Worker/Guest、客户端顺序升级。Worker 按后端上报能力，新控制面兼容旧报告，仅向具备对应能力的实例发送新操作。验收包括新控制面与旧 Worker、新 Worker 与旧 Guest，以及两个 Linux 后端的公开入口。CI 的依赖测试覆盖共享进程和镜像代码，检查反向引入控制面、Kubernetes 或 containerd shim 的情况。

## 2026-12-02 联合验收

在 Linux 6.8 arm64 上运行用户命名空间容器与真实 Firecracker。两个 Worker 通过 mTLS 连接同一套 HTTPS 控制面。容器使用启用项目配额的 XFS，Firecracker 使用私有 Guest 模板和 NFS 磁盘，元数据使用已登记的共享 PostgreSQL 及独立测试 schema。

| 公开入口 | 实际检查和结果 |
| --- | --- |
| Python、TypeScript SDK | 两个 SDK 在两个后端都从原字节偏移重连，验证输入、窗口尺寸、立即 TERM、退出码及超过 4 MiB 后的截断。非 PTY 进程保留二进制 stdout 和独立 stderr。显式 512 字节策略也同时限制实时输出与重放数据源 |
| 远程 CLI 和 MCP | 七个 CLI 子命令通过 HTTPS 运行。重复认领返回同一个 ID，活跃进程阻止 fork 或合并，成功合并后父会话的命令与文件 API 均读到新内容。MCP 启动、输出读取和终止均通过 |
| 浏览器 | Chromium 在控制面输入 Bearer 凭证，在独立预览域加载真实后台服务的 HTML 和相对路径 JavaScript。另一归属人、另一租户、未授权端口和 3128 均被拒绝。保持终端连接时可以停机，重启后原句柄和原浏览器授权失效，重新登录后能够访问。释放认领后访问再次失效 |
| 经典容器 | `exec -it` 验证前台进程组、终端输入、运行中 resize 和退出码 37。`run --policy` 验证主进程及后续 exec 的 cgroup、文件读取、环境与出口约束。[终端脚本](../../sandbox/tests/classic-pty.py) · [服务策略脚本](../../sandbox/tests/service-policy.py) |
| 滚动升级 | 以 `d583bb9` 构建旧 Worker 和旧 Guest。新 Worker 与旧 Guest 的进程操作、授权端口预览返回 409。旧 Worker 缺少 Preview 能力，需要该能力的请求保持排队。两种组合的同步 exec 均返回 `sync-ok`。[兼容性验收](../../sandbox/tests/phase2_compat.py) |

[OpenAPI 3.1.1](../openapi.yaml) 描述了 20 个路径上的 27 个公开操作，已通过独立规范校验及路由对照测试。每个会话最多保留 16 个进程句柄。单进程默认输出窗口 4 MiB，会话共享 16 MiB 输出预算，每页至多 64 KiB。

Linux arm64 全量 Go 测试覆盖真实 PostgreSQL、NFS、XFS、cgroup v2 及桥接网络。全量运行通过 331 个测试及子测试，另外两个分别在隐藏 KVM 设备的环境和连接真实 Chromium 的 Linux 控制面上通过。macOS arm64 通过 `go vet ./...` 和启用 PostgreSQL 用例的 `go test -race -count=1 ./...`。Linux amd64 和 arm64 均通过静态构建。Python SDK 的 8 项与 TypeScript SDK 的 7 项单元测试均通过。

联测还覆盖了立即发送信号、MCP 返回二进制字节、合并后工作区可见性及并发网络清理的回归。容器命令在新工作区读到合并文件，已有活跃进程时目录置换返回 409。删除 veth 时若网络命名空间已先一步回收设备，地址分配仍能释放。

### 复验

以下命令在有 Lima、已登记的 `basalt-sandbox` PostgreSQL 项目和可用 `nfs` profile 的 macOS 开发机执行。测试节点需要 KVM、宿主配置指向的 Guest 模板、静态 BusyBox（含 httpd）、XFS 工具及可用的 NFS 挂载。两个 Worker 可以位于同一测试节点。脚本为每次运行签发证书、划出配额卷、创建并删除独立 schema，然后删除临时实例和卷。依赖及脚本见 [联合验收入口](../../sandbox/tests/cluster-lima.py) 和 [客户端场景](../../sandbox/tests/phase2_roundtrip.py)。

```sh
out=$(mktemp -d)
go build -o "$out/controller" ./cmd/basalt
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o "$out/worker" ./cmd/basalt
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o "$out/guest" ./cmd/basalt-guest
python3 -m venv "$out/venv"
"$out/venv/bin/pip" install ./sdk/python playwright
"$out/venv/bin/playwright" install chromium
npm --prefix sdk/typescript ci && npm --prefix sdk/typescript run build
"$out/venv/bin/python" sandbox/tests/cluster-lima.py --phase2 \
  --server-bin "$out/controller" --worker-bin "$out/worker" --guest-bin "$out/guest" \
  --container-node basalt-sandbox-b basalt-sandbox-b
```

该矩阵使用宿主 root 建立 Linux 命名空间，沙箱命令在工作负载身份下执行。Phase 3 单独验收无宿主 root 的经典常驻服务及其缓存路径。
