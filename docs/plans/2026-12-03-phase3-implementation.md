# Phase 3 实施计划：内存快照恢复、OCI/Kubernetes 接入、Rootless 服务与按需拉取评估

Phase 3 在 [Phase 2 实施与验收](2026-12-02-phase2-implementation.md)（多层 OCI OverlayFS `28.04 ms` 首次创建、`internal/procman` 异步进程与 PTY、服务策略与认证 Preview、OpenAPI 3.1.1、共享运行时依赖门禁）的基础上，正式打通云原生标准接入面与 MicroVM 亚百毫秒内存恢复，并补齐无宿主 root 的经典常驻服务与大镜像按需拉取评估。[ADR-0001](../adr/0001-cloud-native-and-ai-sandbox-substrate.md) · [Phase 2–4 长期路线图](../specs/2026-12-02-phase2-to-phase4-roadmap-design.md)

| 里程碑 | 合入顺序 | 公开入口 |
| --- | --- | --- |
| 3.1 Firecracker 内存快照与 UFFD 评估 | 与 3.2、3.3 并行；先完成单机 API socket 与 Guest 刷盘/熵重置，再接入控制面与暖池 | `POST /v1/sandboxes/{id}/pause`、`/resume`、模板 `snapshot_memory`、CLI/SDK |
| 3.2 OCI Runtime 与 `containerd-shim-basalt-v2` | 先完成 `internal/ocispec` 映射与 OCI CLI，再交付 containerd Runtime v2 ttrpc shim | `basalt oci create/start/state/kill/delete/exec`、Kubernetes `RuntimeClass` |
| 3.3 Rootless 经典常驻服务与缓存路径 | 独立合入，不依赖 3.1/3.2 | 非 root `basalt run/ps/exec/stop/rm`、命名卷、rootless 依赖缓存 |
| 3.4 按需拉取镜像评估（`LayerProvider` / Lazy Pull） | 依赖 Phase 2.1 `internal/image/lower_linux.go` 与 `internal/registry` | `LayerProvider` 内部抽象、eStargz / HTTP Range 实验原型与基准报告 |

---

## 3.1 Firecracker 内存与磁盘一致快照（Pause / Resume）与 UFFD 评估

### 启动模式与状态机

`internal/driver/microvm/vm_linux.go` 扩展 Firecracker 启动模式，在 jailer 内绑定仅 supervisor 可访问的 `api.sock`（保留现有 `--no-api --config-file` 作为不启用快照时的兼容回退）。`internal/driver/microvm/supervisor_linux.go` 与控制面状态机扩展 `Running -> Pausing -> Paused -> Resuming -> Running`：

- **暂停（Pause）顺序**：
  1. 关闭新工具与新异步进程准入；排空在途同步 `OpExec`，并确认无未完成的 `OpInstall` 或 `Fork`（**保留**活跃的 `internal/procman` 异步进程及其 Python/Node 进程内存态与打开文件描述符）；
  2. 向 `basalt-guest` 发送 `OpQuiesce`：执行 `syncfs` 刷盘（根盘与缓存盘），暂停/拒绝新的出口代理连接，防止脏页和半开连接进入快照；
  3. 经 `api.sock` 调用 `PATCH /vm {"state": "Paused"}` 与 `PUT /snapshot/create {"snapshot_path": ..., "mem_file_path": ..., "snapshot_type": "Full"}`，产物写入权限 `0700` 的快照目录，并原子落盘快照清单（记录内核 SHA-256、模板版本、架构、vCPU、内存、磁盘布局摘要与 CPU 特征基线）。
- **恢复（Resume）顺序**：
  1. 校验目标宿主与快照清单的架构、内核 SHA-256、模板版本及虚拟设备布局一致；若不兼容或跨节点迁移至不匹配宿主，按策略回退到现有冷盘启动（`Stopped -> Running`），并通过响应头 `X-Basalt-Resume: memory|disk` 显式告知调用方；
  2. 经 `api.sock` 调用 `PUT /snapshot/load` 与 `PATCH /vm {"state": "Resumed"}`，重新建立 vsock 连接；
  3. **强制首条控制消息 `OpPostRestore`**：在开放任何租户工具或 Preview 入口之前，Guest 必须完成：
     - 调用 `ioctl(RNDADDENTROPY)` 向客机内核注入宿主机新生成的随机熵；
     - 同步客机墙钟并推进 `guestGate.retiredSeq` 与宿主机 `machine.cacheSeq`，阻断快照前迟到的缓存请求；
     - 宿主机为本次恢复会话重建新的临时 TLS CA 与凭据代理上下文，Guest 刷新 `/run/basalt-trust/ca.pem` 绑定挂载/文件内容，确保旧会话 CA 立即失效。

### 多租户隔离与暖池约束

- **会话快照严格归属**：会话级内存快照按 `(Tenant, Owner, SandboxID)` 独立存放，严禁跨租户读取、克隆或复用任何包含租户内存、工作区或凭据的快照。
- **暖池模板内存快照**：模板开启 `snapshot_memory: true` 时，仅允许从 `@basalt-warm-pool` 中性状态（无租户工作区、无密钥凭据、无用户进程）生成只读基线快照；认领时必须完成 `OpPostRestore`（独立熵注入 + 独立 CA + 绑定租户工作区）后方可转入 `Running`。
- **滚动升级与契约**：控制面新增 `POST /v1/sandboxes/{id}/pause` 与 `POST /v1/sandboxes/{id}/resume`；Worker 能力报告新增 `memory_snapshot: bool`，旧 Worker 或旧 Guest 收到暂停请求返回 409；同步更新 [OpenAPI 3.1.1](../openapi.yaml)、`internal/cli/sandbox_remote.go`、Python SDK 与 TypeScript SDK。

### UFFD 按需缺页评估

新增实验模块 `internal/driver/microvm/uffd_linux.go`，实现 `mem_backend: {"backend_type": "Uffd"}` 缺页处理服务，在 `256 MiB`、`1 GiB`、`4 GiB` 三档内存规格下对照全量 `File` mmap 与 `UFFD` 按需加载：

- 记录首次命令完成延迟（P50/P95）、恢复后前 5 秒缺页次数、宿主 RSS 峰值与单机并发密度；
- 以实测数据决定 UFFD 作为默认恢复后端还是大内存模板的可选项，不以猜测拍板。

### 3.1 量化计时边界与验收门槛

在同一 Linux KVM 节点上，会话内启动常驻 Python 解释器（导入标准库及第三方包、写入内存变量并持有打开的文件句柄），连续执行 50 轮 `pause -> resume -> 读取内存变量`。计时起点为发起 `resume` 请求，终点为首条命令读回原内存变量并成功退出：

- **发布门槛**：`resume` 至首条命令完成 **P50 `< 150 ms`**（对比 Phase 1 停机冷恢复基线 `1,988.5 ms`），失败数为 0；
- **安全验收**：验证恢复前后 `/proc/sys/kernel/random/uuid` 序列不重复、旧临时 CA 证书失效、跨租户/跨归属人请求 `pause`/`resume` 返回 404/403，且恢复后的异步进程仍可通过 Phase 2.2 的 WebSocket `attach` 续传输出。

---

## 3.2 OCI Runtime Spec 与 `containerd-shim-basalt-v2`

### 分层设计与依赖边界

严守 [ADR-0001](../adr/0001-cloud-native-and-ai-sandbox-substrate.md) 与 [depguard_test.go](../../tests/depguard_test.go) 的零上层依赖红线：

1. **`internal/ocispec/`（纯标准库 + 内部底座，零 containerd/k8s 依赖）**：
   - 解析 OCI Runtime Spec v1.1/v1.2 `config.json`（`process`、`root`、`mounts`、`hostname`、`linux.{namespaces,resources,seccomp,uidMappings,gidMappings,maskedPaths,readonlyPaths,cgroupsPath}`），映射为 `driver.Spec` 与 `policy.Policy`；
   - 对未声明支持的危险项（未授权宿主机设备节点、未知命名空间、逃逸性挂载传播）默认 fail-closed 拒绝；
   - 提供标准 OCI CLI 子命令 `basalt oci create / start / state / kill / delete / exec`，直接复用 Phase 2.1 多层 IDMAP OverlayFS（[lower_linux.go](../../internal/image/lower_linux.go)）与 Phase 2.2 `internal/procman`（PTY、resize、进程组回收）。
2. **`cmd/containerd-shim-basalt-v2/`（独立二进制，隔离 containerd / ttrpc 依赖）**：
   - 实现 containerd Runtime v2 ttrpc 接口（`Create`、`Start`、`State`、`Kill`、`Delete`、`Exec`、`ResizePty`、`Wait`、`Shutdown`、`Stats`）；
   - 扩展 [depguard_test.go](../../tests/depguard_test.go)，确保 `internal/ocispec`、`internal/driver`、`internal/image`、`internal/procman`、`internal/policy` 均不引入 `github.com/containerd/containerd`、`ttrpc` 或 `k8s.io/*`。

### 双 `RuntimeClass` 映射

| Kubernetes `RuntimeClass` | 底层后端 | 网络与卷映射 |
| --- | --- | --- |
| `basalt-container` | `container` 后端（userns + 多层 OverlayFS + cgroup v2 + allowlist seccomp） | Pod sandbox 容器加入 CNI 创建的 `netns`，同 Pod 业务容器共享该 `netns` 与 IPC，挂载 kubelet 准备的 CSI 卷 |
| `basalt-microvm` | `microvm` 后端（Firecracker KVM + `basalt-guest` PID 1） | Pod 级 Firecracker VM 通过 TAP/virtio-net（或 `tc-redirect-tap`）桥接 CNI `netns`，Pod 内多容器映射为 Guest 内受控工作负载组，CSI 卷通过 virtio-blk / virtiofs 挂载 |

### 3.2 验收矩阵

- **OCI 一致性**：运行 OCI `runtime-tools` 核心生命周期与隔离用例（创建、状态、信号、删除、只读根、maskedPaths、seccomp）。
- **Kubernetes 端到端**：在单节点 K3s / Kind（containerd 2.x）分别注册 `basalt-container` 与 `basalt-microvm` 两个 `RuntimeClass`，验收标准 Pod 创建、CNI Pod-to-Pod 与 ClusterIP Service 通信、`kubectl logs`、`kubectl exec -it`（含终端 resize）、`livenessProbe`/`readinessProbe`、优雅 `SIGTERM` 退出、以及 Pod 删除后宿主机零残留进程、零残留 veth/TAP、零残留 cgroup 与挂载点。

---

## 3.3 Rootless 经典常驻服务与缓存路径

承接 [Phase 2 实施与验收](2026-12-02-phase2-implementation.md) 末行约定，将经典 `basalt run/ps/exec/stop/rm` 的完整生命周期下放至无宿主 root 权限的普通 Linux 用户：

- **状态根与权限**：新增 `internal/runtime/rootless_linux.go`，非 root 环境下默认状态根使用 `$XDG_DATA_HOME/basalt`（回退 `~/.local/share/basalt`），经 `storage.PrivateStateRoot` 强制 `0700` 归属当前用户。
- **命名空间与文件系统**：
  - 自动检测 `/etc/subuid`、`/etc/subgid` 与 `newuidmap`/`newgidmap`；存在委派段时启用多 UID 映射，否则回退为单 UID 映射；
  - 使用 Linux 5.11+ 非特权 `userxattr` OverlayFS，优先复用 Phase 2.1 只读多层，不支持时自动回退物化根树。
- **网络与策略**：
  - `--network none` 与 `--network egress` 直接复用现有 Unix socket 出口代理与 `--policy`（域名白名单、凭据注入、只读遮罩）；
  - 需要出网或 `-p` 端口映射的 `--network bridge` 接入 `pasta` / `slirp4netns`（不调用宿主机 `iptables`，无需 `CAP_NET_ADMIN`）。
- **Cgroup v2 与依赖缓存**：
  - 复用 `BASALT_CGROUP_ROOT` 或 systemd user slice 委派的 `pids`/`memory`/`cpu` 控制器；
  - 端到端验证普通用户下 `fuse2fs` 依赖缓存（`cachemount.CheckScratch`）与 `pipeline run` 共享工作区清理（`filetree.RemoveTree`）。

### 3.3 验收

普通非 root Linux 账户依次执行 `pull`、`run -d --policy`、`exec -it`（含窗口 resize）、命名卷写入并跨容器重启读回、带缓存的 `pipeline run`、`stop`、`rm`，确认退出码、隔离约束与宿主机零残留挂载/进程。

---

## 3.4 按需拉取镜像评估（`LayerProvider` / Lazy Pull）

- **抽象边界**：在 `internal/registry` 与 `internal/image` 之间定义 `LayerProvider` 接口，默认实现仍为现有本地 `Store` 全量解包，确保经典容器、多层 OverlayFS 与 MicroVM ext4 路径行为零回退。
- **评估原型**：实现面向 eStargz（带 TOC 索引）与 OCI HTTP Range 的只读按需层原型：
  - 每个按需拉取的数据块均强制校验 SHA-256 摘要，校验失败直接返回 I/O 错误（fail-closed）；
  - 遇到普通非 eStargz 镜像自动回退全量拉取，不破坏现有公开拉取流程。
- **量化对照与决策门禁**：选用 2–5 GiB 的真实 Python/ML 镜像，在冷节点（空缓存）上对照“全量拉取”与“按需拉取”，记录：
  1. 从发起请求到首条 `python3 -c 'import ...'` 完成的总耗时（P50/P95）；
  2. 首次可用前实际网络读取字节数与本地落盘字节数；
  3. 并发 4 个实例读取同一远端层时的重复请求放大比。
  以实测报告决定 Phase 4 是否将按需后端合入默认发行版。

---

## 3.5 Phase 3 联合验收与升级顺序

| 检查项 | 验收环境 | 通过标准 |
| --- | --- | --- |
| 3.1 内存快照与 UFFD | Linux arm64/amd64 + KVM + Firecracker + 共享 PostgreSQL | 50 轮恢复 P50 `< 150 ms`；Python 内存态保留；熵与 CA 轮换通过；旧 Worker/Guest 滚动兼容通过 |
| 3.2 OCI & containerd shim | Linux + containerd 2.x + Kind/K3s | 双 `RuntimeClass`（container/microvm）Pod 生命周期、CNI、`kubectl exec -it`、清理零残留；`depguard_test.go` 全绿 |
| 3.3 Rootless 常驻服务 | 普通非 root Linux 账户（含 `newuidmap`、`pasta`/`slirp4netns`、`fuse2fs`） | `run/ps/exec -it/stop/rm`、`--policy`、命名卷与缓存流水线全通过 |
| 3.4 Lazy Pull 评估 | 2–5 GiB 真实 OCI/eStargz 镜像 + 私有 Registry | 输出可复现基准数据与字节数对比报告，给出转正或搁置结论 |

升级顺序延续 Phase 2 约定：**控制面 -> Worker / Guest / Shim -> 客户端与 SDK**；所有新增 API 与头部字段同步写入 [OpenAPI 3.1.1](../openapi.yaml) 并经 CI 路由一致性测试校验。
