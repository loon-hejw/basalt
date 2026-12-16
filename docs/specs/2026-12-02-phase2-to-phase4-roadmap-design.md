# basalt Phase 2–4 长期架构路线图与技术设计

- **日期**：2026-12-02
- Phase 2.1–2.4 已在 Linux 用户命名空间容器和 Firecracker 上完成端到端验收（1 GiB 镜像首次创建 P50 `28.04 ms`）。Phase 3–4 详细实施计划已落盘：[Phase 2 验收](../plans/2026-12-02-phase2-implementation.md) · [Phase 3 实施计划](../plans/2026-12-03-phase3-implementation.md) · [Phase 4 实施计划](../plans/2026-12-03-phase4-implementation.md)
- **架构决策依据**：[ADR-0001：云原生与 AI 沙箱的共同基础底座](../adr/0001-cloud-native-and-ai-sandbox-substrate.md)
- **前序设计**：[统一容器与沙箱架构设计](2026-11-30-unified-container-sandbox-design.md) · [macOS 上的 Linux OCI 沙箱评估](2026-12-01-macos-microvm-evaluation.md)

---

## 1. 现状基线与演进锚点

截至 `2026-12-02`（基线提交 `d583bb9` 及随后的镜像层限额与网络锁加固），Phase 1 已交付完整的统一运行时基线。实测基准（见 [sandbox/README.md](../../sandbox/README.md#linux-启动延迟基线) 与 [macOS microVM 评估](2026-12-01-macos-microvm-evaluation.md)）清晰标出了 Phase 2–4 的四大突破锚点：

| 维度 | Phase 1 实测现状 | 暴露出的瓶颈 / 缺口 | 对应演进阶段 |
| --- | --- | --- | --- |
| **大镜像容器冷启动** | `container` 1 GiB 镜像含导入至首条命令 P50 为 1,588.5 ms，已导入后首次创建至首条命令 P50 为 518.6 ms | 首次物化需要合并拷贝，不同 `serviceUID` 各占用一个根目录 | **Phase 2.1**（直挂多层 OverlayFS + IDMAP） |
| **交互式工作负载** | 同步 `OpExec`（上限 600s、无交互 stdin） | 缺少后台常驻进程、PTY 窗口缩放、断线重连与带认证 Preview URL | **Phase 2.2 & 2.3** |
| **MicroVM 停启恢复** | `microvm` 停机后冷恢复 `1,988.5 ms`（Warm Pool 命中 `45.2 ms`） | 冷恢复无法保留运行中的解释器/内存态；大镜像首次拉取带宽高 | **Phase 3.2 & 3.3**（内存快照 + UFFD / Lazy Pull） |
| **云原生与跨平台生态** | 已有独立控制面 + SDK；Apple Silicon VZ 原型 `364 ms` / `110.3 MiB RSS` | 缺少 OCI Runtime / `containerd-shim-v2` / K8s 接入、macOS VZ 正式驱动、多活高可用与计量 | **Phase 3.1 & Phase 4** |

```mermaid
flowchart LR
  P1["Phase 1 (已完成)<br/>统一运行时 + 安全基线"] --> P2["Phase 2 (已验收)<br/>共享底座原语 + 交互式闭环"]
  P2 --> P3["Phase 3 (6-8周)<br/>云原生标准面 + MicroVM 内存快照"]
  P3 --> P4["Phase 4 (6-8周)<br/>macOS VZ + K8s 编排 + 规模化"]

  subgraph P2S["Phase 2 关键交付"]
    M21["2.1 多层 OCI OverlayFS + IDMAP"]
    M22["2.2 统一 internal/procman (异步/PTY)"]
    M23["2.3 ModeService Policy + 认证 Preview URL"]
    M24["2.4 OpenAPI 3.1 + 远程集群 CLI"]
  end

  subgraph P3S["Phase 3 关键交付"]
    M31["3.1 OCI Runtime + containerd-shim-v2"]
    M32["3.2 Firecracker 内存快照 + UFFD 评估"]
    M33["3.3 Rootless 常驻服务 + Lazy Pull 评估"]
  end

  subgraph P4S["Phase 4 关键交付"]
    M41["4.1 Apple Silicon Go vz 正式驱动"]
    M42["4.2 K8s agent-sandbox CRD + 控制面热备"]
    M43["4.3 租户计量 + OTel + CDI GPU + 互操作"]
  end
```

---

## 2. Phase 2：共享底座原语与交互式闭环（4–6 周）

Phase 2 先实现 Phase 3 的 Kubernetes/containerd 接入也会使用的镜像与进程管理能力。四个里程碑的接口、发布顺序、兼容条件及双后端验收用例见 [Phase 2 实施与验收](../plans/2026-12-02-phase2-implementation.md)。

### 2.1 直挂 OCI 多层 OverlayFS + `MOUNT_ATTR_IDMAP`

- 对已导入的 1 GiB 镜像，从首次发起创建到首条命令完成的 P50 目标为 `< 150 ms`。不同 `serviceUID` 的经典容器与沙箱共享只读层。单独报告导入与完整冷启动成本。
- **涉及模块**：
  - Linux 导入时准备可挂载的只读层，保留原始 DiffID 和供 `image.View`、ext4 使用的成员索引。按宿主支持的格式表示 whiteout 与 opaque 目录，继续执行单层字节数与条目数限制。
  - `internal/image/overlay_linux.go` & `internal/image/rootfs.go`：利用已有的 `MountOverlay(lowers []string, upper, work, merged)` 接口，在 Linux 5.19+ 且底层文件系统支持 idmapped mount 时，对每个不可变只读下层目录执行 `OpenTree(OPEN_TREE_CLONE)` + `MountSetattr(MOUNT_ATTR_IDMAP | MOUNT_ATTR_RDONLY | MOUNT_ATTR_NOSUID | MOUNT_ATTR_NODEV)` 后组合为多层 OverlayFS。
  - **优雅回退**：当镜像层数超过内核 OverlayFS 下层栈上限（如 128 层）或宿主内核/文件系统不支持 lowerdir idmap 时，自动回退到现有合并物化路径（`MaterializeRoot`/`MaterializeServiceRoot`）。
  - `internal/image/manifest.go`：`PruneLayers` 基于活跃镜像清单与 `image-pins` 精确回收未引用层与缓存目录。

### 2.2 统一异步进程与交互式 PTY 引擎（`internal/procman`）

- **目标**：用一套共享引擎同时支撑 AI 沙箱的后台长驻进程/PTY、经典 `basalt exec -it`、以及 Phase 3 `containerd-shim-basalt-v2` 的 Pod `Exec`/`Attach`。
- **涉及模块**：
  - `[NEW] internal/procman/`：
    - 进程句柄：为每个异步进程分配稳定 `process_id`，管理生命周期（`running`/`exited`）、退出码/信号、可选 PTY（`posix_openpt` + `TIOCSWINSZ` 窗口缩放）。
    - **有界环形输出缓冲**：默认每进程 `4 MiB`（可配上限），记录单调递增字节偏移 `offset`，支持客户端携带 `?offset=<seq>` 断线重连无损续传（超出环形窗时明确返回截断标记 `truncated: true`）。
    - 进程组回收：复用 `internal/core/process` 的 `Setpgid` + `waitid(WNOWAIT)` 机制，杜绝孤儿孙进程与 PID 复用误杀。
  - `internal/rpc/rpc.go` & `cmd/basalt-guest/main_linux.go`：
    - Guest 和容器通过进程 RPC 提供启动、列举、信号、窗口尺寸、输入和输出读取。客户端通过控制面的进程资源建立 WebSocket。
    - Guest 侧所有后台进程统一托管在 `policy-workloads` 子 cgroup 下，受 `policy.PidsMax` 约束，并在 `OpShutdown` 时由 `guestGate` 统一终止与回收。
  - `internal/sandbox/session/*` & `internal/cluster/api.go`：
    - 对外暴露 `POST /v1/sandboxes/{id}/processes`、`GET /v1/sandboxes/{id}/processes`、`POST .../signal`、`POST .../resize` 和 WebSocket `GET .../attach`。Linux 容器的会话 supervisor 与 Firecracker Guest 分别持有进程，断开连接后可重连原句柄。
  - `internal/tools/mcp.go` & `sdk/{python,typescript}`：
    - MCP 新增后台进程启停与输出拉取工具；Python/TS SDK 新增 `start_process()`、`attach_process()`、`resize_pty()`、`signal_process()` 与断线重连封装。

### 2.3 策略打通 `ModeService` 与带认证的 Preview URL

- **目标**：消除 `ModeService` 与 `ModeSession`/`ModeJob` 在安全策略上的割裂，并为 Web/Coding Agent 提供租户严格隔离的端口预览入口。
- **涉及模块**：
  - `internal/driver/policy.go` & `internal/policy/policy.go`：
    - 解除对 `ModeService` 的策略禁令，使经典常驻服务同样可绑定 `policy.yaml`（资源上限、出口域名白名单、凭据注入）。
    - 在 `Policy` 中新增 `AllowPreviewPorts []int`（默认空 = 禁止暴露，强制黑名单拦截 `3128` 等代理端口，并在 `Restrict()` 中按交集收紧）。
  - `[NEW] internal/preview/`、`internal/cluster/api.go`、`internal/cluster/worker.go`、`cmd/basalt-guest/main_linux.go`：
    - 浏览器通过控制面 Bearer 或可信身份网关认证。把浏览器、归属人和目标端口绑定到短期票据，在独立预览域换取 Secure、HttpOnly Cookie。
    - **数据通路**：`Client HTTPS -> Controller/Preview Gateway（鉴权 + 速率限制 + Host 校验）-> Worker mTLS /internal/preview/{driver}/{id}/{port} -> Guest vsock 转发至 127.0.0.1:<port>`（容器模式经 `netns` dial 沙箱 loopback），沙箱无需开放桥接或公网 IP。
    - 每个沙箱端口独占一个预览来源（`https://<port>-<id>.preview.example`）。路径入口 `/v1/sandboxes/{id}/preview/{port}/...` 跳转到该来源。签发和访问均写入审计日志。

### 2.4 契约与远程 CLI 收口

- `[NEW] docs/openapi.yaml`：为全部 `/v1/*` 集群接口提供 OpenAPI 3.1 规范，在 CI 中增加路由一致性测试校验 `internal/cluster/api.go` 与 `docs/openapi.yaml` 同步。
- `internal/cli/`：补齐远程集群客户端子命令（`basalt sandbox --server <url> claim / release / fork / merge / ps / logs / preview`），支持环境变量与配置文件读取控制面地址、CA 与 Token。

---

## 3. Phase 3：云原生标准接入面与亚百毫秒 MicroVM 弹性（6–8 周）

### 3.1 OCI Runtime Spec 适配与 `containerd-shim-basalt-v2`

- **目标**：使 `basalt` 成为标准 Kubernetes `RuntimeClass`（同时提供 `basalt-container` 与 `basalt-microvm` 两种隔离级别），直接复用 K8s 调度器、CNI 网络与 CSI 存储。
- **涉及模块**：
  - `[NEW] internal/ocispec/`：解析标准 OCI `config.json`（`process`、`root`、`mounts`、`linux.namespaces`/`resources`/`seccomp`/`uidMappings`），无损映射为 `driver.Spec` + `policy.Policy`；实现标准 OCI 生命周期动词 `create`、`start`、`state`、`kill`、`delete`。
  - `[NEW] cmd/containerd-shim-basalt-v2/`：实现 containerd Runtime v2 ttrpc shim，复用 Phase 2 的多层 OverlayFS（只读下层共享）与 `internal/procman`（支撑 `kubectl exec -it` / `kubectl attach` / `resize`）；Pod 级沙箱容器承接 CNI `netns`，业务容器加入同一 Pod 网络命名空间或对应 Firecracker microVM。
  - **边界门禁**：在 `tests/` 中新增校验，确保 `internal/driver`、`internal/image`、`internal/policy`、`internal/procman` 不引入 `containerd` 或 `k8s.io/*` 依赖。

### 3.2 Firecracker 内存 + 磁盘一致性快照（Pause / Resume）与 UFFD 评估

- **目标**：将 MicroVM 会话恢复与 Fork 延迟从 `~2,000 ms` 压至 **`< 150 ms`**，并完整保留运行中的 Python/Node/JVM 进程内存态。
- **涉及模块**：
  - `internal/driver/microvm/vm_linux.go` & `supervisor_linux.go`：
    - 支持通过 Firecracker API Unix socket 启动可快照 VM（替代仅 `--no-api` 启动），编排 `PATCH /vm {state: "Paused"}` -> `PUT /snapshot/create {snapshot_path, mem_file_path}` -> `PUT /snapshot/load` -> `PATCH /vm {state: "Resumed"}`。
  - `cmd/basalt-guest/main_linux.go`：
    - 暂停前执行 `OpQuiesce`：刷新文件系统（`syncfs`）、挂起活跃出口代理连接、准备快照态；
    - 恢复后强制首包执行 `OpPostRestore`：向内核注入宿主生成的新随机熵（`ioctl(RNDADDENTROPY)`）、推进 `cacheSeq`、重建 vsock 与新会话临时凭据代理 CA。
  - **多租户安全红线**：
    - 内存快照严格按 `(Tenant, Owner)` 隔离，禁止跨租户共享任何含租户数据或凭据的内存镜像；
    - Warm Pool 模板级内存快照仅允许从无租户数据、无密钥的中性模板态生成，认领后经 `OpPostRestore` 注入独立熵与凭据后再绑定租户工作区。
  - `internal/cluster/api.go` & `pool.go`：新增 `POST /v1/sandboxes/{id}/pause`、`/resume` 与模板选项 `snapshot_memory: true`。
  - `[NEW] internal/driver/microvm/uffd_linux.go`：独立原型评估 `userfaultfd` 按需缺页加载对比全量 `mmap` 的冷页延迟与单机内存密度，以实测数据决定默认策略。

### 3.3 Rootless 常驻服务与 `LayerProvider` 按需拉取评估

- **Rootless 经典服务**：新增 `internal/runtime/rootless_linux.go`，非 root 运行时将默认状态根迁至 `$XDG_DATA_HOME/basalt`（`0700`），通过 `newuidmap`/`newgidmap` + `userxattr` OverlayFS + `pasta`/`slirp4netns`（或复用 `--network egress` Unix socket 代理）支持普通用户完整运行 `basalt run/ps/exec/stop/rm`。
- **按需拉取镜像评估（Lazy Pull）**：在 `internal/registry` 与 `internal/image` 间抽象 `LayerProvider` 接口，优先验证 **eStargz / OCI HTTP Range FUSE** 后端，以 2–5 GiB ML/Python 镜像首次执行前的实际网络读取字节数作为决策依据。

---

## 4. Phase 4：跨平台产品化、K8s 编排融合与企业级规模化（6–8 周）

### 4.1 Apple Silicon `Go vz` 正式接入 `--driver microvm`

基于已完成的对比原型（[2026-12-01-macos-microvm-evaluation.md](2026-12-01-macos-microvm-evaluation.md)，实测启动 `364 ms` / RSS `110.3 MiB` / APFS 克隆 `3 ms`）：
- `[NEW] cmd/basalt-vz-helper/`（`//go:build darwin && cgo`）：将 `Code-Hex/vz/v3` 的 CGO 依赖隔离在独立 helper 进程中，保持主 `basalt` 二进制纯 Go 静态构建与现有依赖门禁；
- `[NEW] internal/driver/microvm/vm_darwin.go`：接入现有 supervisor 持久化租约、vsock 7000 `basalt-guest`、只读/可写 OCI ext4 盘、宿主 egress 代理与 APFS `clonefile` Fork；
- 发布流水线补齐 Apple `com.apple.security.virtualization` entitlement 签名、公证及多版本 macOS 回归验证。

### 4.2 Kubernetes `agent-sandbox` 控制器适配与控制面高可用

- **K8s 原生沙箱编排**：提供面向 Kubernetes 的 `SandboxTemplate` / `SandboxWarmPool` / `SandboxClaim` CRD 适配层，底层调度至 `RuntimeClass: basalt-microvm` 或 `basalt-container`，与现有独立 PostgreSQL 控制面共享同一套规格模型与 SDK 契约。
- **独立控制面高可用**：在 `internal/cluster/store.go` 与 `server.go` 中引入 PostgreSQL `LISTEN/NOTIFY` 跨实例唤醒机制，支持主备多副本部署，在主控节点失联后 `< 5s` 自动完成 leader 租约切换与无损对账恢复。

### 4.3 租户计量、可观测性、CDI GPU 与生态互操作

- **租户用量计量与 Tracing**：输出不可变计量事件流（`vcpu_seconds`、`mem_mib_seconds`、`disk_gib_hours`、`egress_bytes`），在控制面 / Worker / Guest 之间打通 OpenTelemetry Trace Context。
- **GPU 调度（CDI）**：扩展 Worker 节点能力报告与调度器资源维度，基于 **CDI（Container Device Interface）** 为 `container` 后端统一支持云原生 GPU Pod 与 AI 推理/训练沙箱的按卡配额与设备挂载。
- **Podman / BuildKit 互操作**：建立自动化互操作回归套件，验证 `basalt` 与 Podman、BuildKit 之间 OCI 镜像导出/导入、构建缓存与安全策略的双向兼容。

---

## 5. 跨阶段安全红线与量化验收门禁

| 阶段 | 安全与架构红线 | 量化性能与功能验收门禁 |
| --- | --- | --- |
| **Phase 2** | Preview 按租户与归属人隔离，拒绝内部代理端口 3128。共享镜像与进程代码受依赖测试约束 | 1 GiB 镜像已导入后首次创建至首条命令 P50 < 150 ms，挂载树与物化树等价。两个 SDK 在 Linux 双后端通过 PTY 和重连测试。仅 Bearer 集群通过浏览器预览测试，CI 校验 OpenAPI 路由 |
| **Phase 3** | 内存快照严禁跨租户复用带密钥/数据态；恢复后必经 `RNDADDENTROPY` 与新 CA 重建；底座零 `k8s.io`/`containerd` 依赖 | Firecracker `pause -> resume` 保留 Python 内存变量且首条命令 P50 `< 150 ms`；`containerd-shim-basalt-v2` 在 Kind/K3s 完成 Pod 全生命周期、CNI 网络与资源回收；Rootless `basalt run/ps/exec/stop/rm` 端到端通过；Lazy Pull 输出 2+ GiB 镜像首次可用前实际拉取字节报告 |
| **Phase 4** | 主 `basalt` CLI 维持 `CGO_ENABLED=0`（CGO 仅限 `basalt-vz-helper`）；依赖边界门禁全绿 | Apple Silicon `--driver microvm` 通过 OCI 启停、持久化、egress 与 fork 回归；控制面主节点强杀 `< 5s` 备节点无损接管；CDI GPU 与 Podman/BuildKit 互操作测试通过 |
