# basalt Phase 5–6 演进架构与技术设计

- **日期**：2026-12-04
- **架构决策依据**：[ADR-0002：Phase 5–6 演进决策](../adr/0002-phase5-to-phase6-agent-substrate-evolution.md) · [ADR-0001：云原生与 AI 沙箱共同基础底座](../adr/0001-cloud-native-and-ai-sandbox-substrate.md)
- **前序路线图**：[Phase 2–4 长期架构路线图与技术设计](2026-12-02-phase2-to-phase4-roadmap-design.md)
- **配套实施计划**：[Phase 5 实施计划](../plans/2026-12-04-phase5-implementation.md) · [Phase 6 实施计划](../plans/2026-12-04-phase6-implementation.md)

---

## 1. 基线差距与演进锚点

截至 2026-12-04，Phase 1–4 完成了统一底座、交互式进程与 Preview、OCI/containerd shim 骨架、Firecracker 内存快照原型、Rootless、macOS `Go vz`、K8s `agent-sandbox` 控制器、控制面热备及计量/OTel/CDI 解析核心。对照真实压测数据与头部开源 AI 沙箱生态，Phase 5–6 聚焦以下 6 个核心突破点：

| 维度 | 当前基线现状 | 关键缺口 | 目标阶段 |
| :--- | :--- | :--- | :--- |
| **MicroVM 内存恢复与分支** | `File` 后端 256 MiB 恢复至首条 Python 命令 P50 `1,509.32 ms`（`passed: false`），仅支持单代 `pause/resume` | 未达 `< 150 ms` 门禁；缺少 WarmPool 内存基线、多代命名检查点、`Rewind` 与内存级 `Fork` | **Phase 5.1** |
| **本地—云端开发体验** | 已有本地 CLI 与远程 HTTPS SDK，但两者配置和调用路径割裂 | 缺少声明式 `Sandboxfile`、`basalt sandbox up`、SDK 本地直连模式与一站式 MCP Tool Bundle | **Phase 5.2** |
| **K8s 强隔离运行时** | `containerd-shim-basalt-v2` 已打通容器路径并预留 `basalt-microvm-oci` | 缺少实际的 Firecracker Pod VM 二进制（CNI TAP/virtio-net + 多容器 Guest + CSI Block） | **Phase 5.3** |
| **多模态 Agent 工作负载** | 具备 `procman` 异步进程/PTY 与认证 `preview` 网关 | 缺少官方有状态 Code Interpreter、Browser-Use（CDP）与 Desktop（noVNC）标准套件 | **Phase 6.1** |
| **嵌套测试栈与大模型卷** | 具备 `LayerProvider`、`lazylayer` 与 `CacheMounts` | 缺少 MicroVM 内安全嵌套子容器（Safe DinD）与多实例共享只读 OCI Image Volumes | **Phase 6.2** |
| **企业治理与异构硬件** | 具备域名/SNI 出口代理与 `internal/driver/cdi` 解析核心 | 缺少 L7 方法/路径策略与 Vault 动态凭据、容器实机 CDI GPU 挂载与 MicroVM VFIO/TEE 接口 | **Phase 6.3** |

```mermaid
flowchart TB
  subgraph P5["Phase 5：状态速度 · 同构体验 · K8s 强隔离闭环"]
    T51["5.1 UFFD &lt;150ms + WarmPool 内存基线<br/>Checkpoint / Rewind / Memory Fork"]
    T52["5.2 Sandboxfile + Local-First CLI<br/>统一 Local/Cluster SDK + MCP Bundle"]
    T53["5.3 basalt-microvm-oci Pod VM<br/>containerd-shim + CNI + CSI Block"]
  end

  subgraph P6["Phase 6：多模态套件 · 嵌套容器 · 企业治理"]
    T61["6.1 模板 + 协议网关套件<br/>Code Interpreter / Browser CDP / Desktop noVNC"]
    T62["6.2 MicroVM 内 Safe DinD<br/>只读 OCI Image Volumes (LayerProvider)"]
    T63["6.3 L7 出口治理 + Vault 凭据<br/>CDI GPU 实机执行 + TEE 驱动预研"]
  end

  T51 --> T61
  T52 --> T61
  T53 --> T62
  T53 --> T63
```

---

## 2. Phase 5 技术设计

### 2.1 内存快照工程化：UFFD `< 150 ms`、WarmPool 内存基线与 `Checkpoint / Rewind / Memory Fork`

#### 恢复延迟优化（`< 150 ms` 门禁）
- **热页预取（Working-Set Hinting）**：在 `pause` 阶段记录 Guest 活跃工作集页表索引（`hotpages.bin`，基于 `mincore` 或 UFFD 首次恢复热点页追踪），在 `loadMemory()` 启动 `pageServer`（[uffd_linux.go](../../internal/driver/microvm/uffd_linux.go)）后异步批量 `UFFDIO_COPY` 预填充内核态与 `basalt-guest` 关键页，减少恢复后前 5 秒同步缺页阻塞。
- **本地 NVMe 只读缓存钉选**：强化 `JailBase/.checkpoints/<id>/<gen>` 的本地缓存命中与 SHA-256 校验（[snapshot_linux.go](../../internal/driver/microvm/snapshot_linux.go)），避免同节点恢复走 NFS 远程读取 `memory`/`state`。
- **WarmPool 内存基线（`snapshot_memory: true`）**：
  - 在 `SandboxTemplate`（[pool.go](../../internal/cluster/pool.go)）新增 `snapshot_memory: bool`；
  - 模板发布或预热时在中性租户 `@basalt-warm-pool` 下创建无密钥、无租户数据的通用内存基线快照；
  - `POST /v1/sandboxclaims` 认领时，直接从该内存基线通过 UFFD 恢复，并在暴露 `tools.sock` 之前强制执行 `OpPostRestore`（注入 256-bit 新熵 `RNDADDENTROPY` + `RNDRESEEDCRNG` + 校时 + 全新临时 CA + 挂载租户 Workspace）。

#### 多代命名检查点、`Rewind` 与内存级 `Fork`
- **数据模型**：新增 `lksb_checkpoints(id, sandbox_id, tenant, owner, name, parent_checkpoint, generation, memory_sha256, state_sha256, root_sha256, created_at)` 表，每代快照落盘至不可变目录 `memory-<gen>`（`0700` 目录、`0440` 文件）。
- **新增公共 API（纳入 [docs/openapi.yaml](../openapi.yaml)）**：
  - `POST /v1/sandboxes/{id}/checkpoints`：在运行态沙箱上执行一次静默冻结—落盘—恢复（live checkpoint）并命名，返回 `Checkpoint` 记录；
  - `GET /v1/sandboxes/{id}/checkpoints`：按时间倒序分页列出当前沙箱的检查点；
  - `POST /v1/sandboxes/{id}/rewind`（body: `{"checkpoint_id": "..."}`）：将沙箱磁盘与内存态安全回滚至指定检查点（要求无未确认的并发写竞争，回滚后同样执行 `OpPostRestore`）；
  - `POST /v1/sandboxes/{id}/fork` 扩展可选参数 `from_checkpoint` 与 `mode: "disk" | "memory"`：支持从指定内存检查点秒级克隆出多个并行分支子沙箱，所有子分支均获得独立新熵、独立临时 CA 与独立 CoW `root.ext4`。
- **安全红线**：严格校验 `(tenant, owner, sandbox_id)` 归属；严禁跨租户复用带租户数据的检查点；活跃后台进程存在时按策略拒绝不安全覆盖或显式要求静默冻结。

---

### 2.2 Local-First 同构体验：`Sandboxfile`、本地直连 SDK 与 MCP Tool Bundle

#### 声明式 `Sandboxfile`（`internal/sandboxfile`）
- 纯 Go 独立包 `internal/sandboxfile`（零上层依赖，纳入 `TestSharedRuntimeDependencyBoundaries`），解析并严格校验 YAML/JSON 格式的 `Sandboxfile`：
  ```yaml
  version: 1
  name: py-agent
  image: ghcr.io/org/python-dev:3.12
  driver: auto # macOS arm64 -> microvm (vz), Linux KVM -> microvm, fallback -> container
  resources: { cpus: 2, memory_mib: 1024, disk_gib: 4 }
  working_dir: /workspace
  policy:
    network: egress
    allow_domains: ["pypi.org", "github.com"]
    deny_read: ["~/.ssh", "/etc/shadow"]
    secrets: ["GITHUB_TOKEN"]
  packages: ["ripgrep", "jq"]
  cache_mounts:
    - { tool: pip, mode: readonly, lockfile: requirements.txt }
  preview_ports: [3000, 8080]
  ```
- 提供两个零差异转换函数：`ToDriverSpec()`（供本地 `basalt sandbox up` 直接驱动本机后端）与 `ToClusterTemplate()`（供 `basalt sandbox build-template` 推送至集群控制面或生成 K8s `SandboxTemplate` YAML）。

#### 本地直连 CLI 与统一 SDK 传输层
- **CLI**：新增 `basalt sandbox up [Sandboxfile]`、`down`、`status`、`build-template`，本机按目录项目哈希管理本地沙箱生命周期，无需启动 PostgreSQL 或配置 TLS 证书。
- **Python & TypeScript SDK**：抽象 `Transport` 接口，新增 `LocalTransport`（通过本地 `basalt` 二进制的私有 Unix socket 或 JSON-RPC stdio 桥接），支持 `Client.local(driver="auto")` / `BASALT_SERVER=local://` 与现有 `https://` 远程控制面**100% 相同的方法签名与返回结构**。
- **MCP Tool Bundle**：在既有 MCP Server 上提供 `basalt sandbox mcp --from Sandboxfile` 一键启动命令，按最小权限集暴露 `exec`、`process_*`、`fs_*`、`preview`、`checkpoint`、`rewind`、`fork` 工具集与 `sandbox://` 资源，开箱接入 Claude Code、Cursor 与自研 Agent。

---

### 2.3 `basalt-microvm-oci` Pod VM 与 K8s 双 `RuntimeClass` 闭环

#### 架构边界
- 新增 Linux 专用入口 **`cmd/basalt-microvm-oci/`**（或独立子包供 `cmd/containerd-shim-basalt-v2` 调用，通过 `Makefile` `build-linux` 与 `containerd-shim` 一并构建），将 Kubernetes Pod 生命周期映射为“**一 Pod 一 Firecracker MicroVM，VM 内托管多容器工作负载组**”。
- 复用 `internal/ocispec` 的 fail-closed `config.json` 校验与 `internal/driver/microvm` 的 Jailer/Firecracker 生命周期原语，**不向共享运行时引入 `containerd` 或 `k8s.io` 依赖**。

#### 关键子系统映射
1. **CRI PodSandbox 与多容器组**：
   - 收到 `io.kubernetes.cri.container-type=sandbox` 的 `create` 请求时启动 Firecracker Pod VM 与 `basalt-guest`；
   - 收到同 Pod 内 `container` 请求时，通过 Pod VM 的 vsock 控制面在 `basalt-guest` 内创建独立子 cgroup v2、独立 mount/pid/uts 命名空间与只读/可写 rootfs，共享同一 Pod 网络命名空间与 IPC。
2. **CNI 网络桥接（TAP + `virtio-net`）**：
   - 在 containerd 预先创建好的 Pod netns（`/proc/<pid>/ns/net` 或 `/var/run/netns/...`）内创建 TAP 设备并通过 `tc` / 轻量 L2 桥接或 MACVTAP 接入 CNI veth，将 TAP fd 传入 Firecracker `virtio-net`，自动同步 Pod IP、默认路由与 `/etc/resolv.conf`，实现与现有 Calico/Cilium/Flannel CNI 零侵入兼容。
3. **CSI 存储映射**：
   - `volumeMode: Block` 的 PVC（已由 [cmd/basalt-k8s-controller/main.go](../../cmd/basalt-k8s-controller/main.go) 强制校验）直接以 `virtio-blk` 挂载入 Pod VM；
   - `emptyDir` 与 `projected`（ConfigMap/Secret）通过受限只读镜像盘或 vsock 同步挂载至目标容器路径，严禁 `hostPath`。
4. **注解与策略贯通**：读取 `cmd/basalt-k8s-controller` 校验透传的 `basalt.io/policy`、`basalt.io/cache-mounts`、`basalt.io/preview-ports` 注解，使 K8s Pod 与独立控制面具备一致的默认断网和出口白名单治理。

---

## 3. Phase 6 技术设计

### 3.1 多模态沙箱套件（模板 + 协议网关，内核零污染）

所有多模态能力均位于 `templates/` 与可选协议适配层，**严禁向 `internal/core/*`、`internal/driver/*` 或 `cmd/basalt-guest` 引入任何浏览器、GUI 或语言运行时依赖**：

1. **Stateful Code Interpreter（`templates/code-interpreter/`）**：
   - 基于标准 Python/Node OCI 镜像内置轻量常驻执行内核（REPL daemon），由现有 `internal/procman` 启动并保活；
   - SDK 提供薄封装 `sandbox.run_code(code, language="python")`，通过单次请求复用常驻解释器上下文（保留变量、导入模块与文件句柄），将单次执行延迟压至 `< 15 ms`（与 Phase 5.1 内存快照结合后，可实现带预加载变量/数据帧的秒级恢复）。
2. **Browser-Use 沙箱（`templates/browser/`）**：
   - 提供精简无头 Chromium + Playwright OCI 模板，仅监听沙箱内 `127.0.0.1:9222`（CDP）；
   - 复用 [internal/preview](../../internal/preview) 的租户/Owner 认证网关与 WebSocket 转发能力，暴露带短时效签名的 CDP WebSocket 入口；浏览器所有外访流量强制经由宿主 `egress` 代理，天然受 `Policy.AllowDomains` 与零明文凭据保护。
3. **Desktop / Computer-Use 沙箱（`templates/desktop/`）**：
   - 提供 Xvfb + 轻量窗口管理器 + noVNC + 键鼠自动化辅助服务的标准 OCI 模板，同样经由认证 `preview` 网关暴露只读/可操作视图，并纳入现有 `lksb_usage_events` 资源计量。

---

### 3.2 MicroVM 内受控容器（Safe DinD）与 OCI Image Volumes

#### Safe DinD（MicroVM 内运行受控子容器）
- 利用 `basalt` 自带纯 Go 容器运行时的优势，在 Firecracker / macOS `Go vz` 模板镜像中预置静态编译的 `basalt`（Linux arm64/amd64），使 Agent 能够在 MicroVM 内部通过 `basalt run` / `basalt pipeline run` 安全拉起 PostgreSQL、Redis、MinIO 等集成测试依赖。
- **安全边界**：完全不暴露宿主机任何 socket 或特权；子容器嵌套在 MicroVM 独立 Guest 内核之内，所有外网拉取与出向请求仍经过宿主 `egress` 代理，磁盘受 MicroVM 根盘容量与 XFS/ext4 上限硬约束。

#### 只读 OCI Image Volumes（基于 `LayerProvider`）
- 在 `driver.Spec`、`Sandboxfile` 与 `docs/openapi.yaml` 新增 `image_volumes: [{ image, mount_path, read_only: true }]`：
  - **Container 后端**：复用 [internal/image/provider.go](../../internal/image/provider.go)、[lower_linux.go](../../internal/image/lower_linux.go) 与 [lazylayer](../../internal/registry/lazylayer/layer.go)，以只读 IDMAP OverlayFS 或 eStargz 按需视图直接挂载到目标路径，多沙箱零拷贝共享；
  - **MicroVM 后端**：将只读 OCI 制品物化为共享只读 ext4 磁盘（`virtio-blk` RO）附加到多个 MicroVM 实例，实现业务代码镜像与数 GiB 模型权重/工具链的彻底解耦。

---

### 3.3 L7 细粒度出口治理、CDI GPU 实机执行与 TEE 预研

1. **L7 出口治理与外部 Vault 集成（`internal/egress/`）**：
   - 在现有 `Policy` 上扩展可选 `http_rules: [{ host, methods, path_prefixes, redact_headers }]` 与审计事件流（记录方法、主机、路径前缀、决策结果，不记录敏感明文）；
   - 新增可插拔 `CredentialProvider` 接口，除静态环境变量注入外，支持在会话创建或恢复时对接外部 Vault / STS 动态签发短时效、最小权限凭据，且仍坚持零明文入沙箱。
2. **CDI GPU 实机执行链（`internal/driver/cdi/` → `internal/driver/container/` & `internal/ocispec/`）**：
   - 将已落地的 [internal/driver/cdi/cdi.go](../../internal/driver/cdi/cdi.go) 接入 Linux 容器初始化流程（[internal/driver/container/isolation/](../../internal/driver/container/isolation) 与 [internal/ocispec/bundle.go](../../internal/ocispec/bundle.go)），在非特权模式下创建 allowlist 设备节点（`/dev/nvidia*` 等）并只读挂载驱动库与设备 cgroup 白名单；
   - Worker 心跳上报真实 `allocatable_gpus` 与可用 CDI 设备列表，由集群控制面执行排他设备绑定（避免多沙箱争抢同一张物理卡）。
3. **MicroVM VFIO GPU 与机密计算（CoCo / TEE）预研**：
   - 在 `internal/driver/microvm` 定义可插拔 `ConfidentialBackend` / `PCIDevice` 扩展点，形成面向 AMD SEV-SNP / Intel TDX 与 VFIO GPU 直通的技术可行性评估与接口规范，不破坏现有标准 Firecracker KVM 路径。

---

## 4. 依赖边界与兼容性红线

- **持续扩展 [tests/depguard_test.go](../../tests/depguard_test.go)**：
  - `internal/sandboxfile/...` 必须纳入 `TestSharedRuntimeDependencyBoundaries`，严禁依赖 `internal/cluster`、`k8s.io/*`、`containerd`、`otel`、`vz`；
  - `cmd/basalt-microvm-oci`（Linux）严禁依赖 `k8s.io/*`、`sigs.k8s.io/controller-runtime`、`github.com/lib/pq`、`github.com/Code-Hex/vz`；
  - `cmd/basalt-guest` 与 `cmd/basalt-proxy` 继续严禁引入 `otel`、浏览器/GUI 或任何重量级第三方 SDK。
- **向后兼容**：所有 Phase 5–6 新增 API 字段（`snapshot_memory`、`from_checkpoint`、`image_volumes`、`http_rules`）均保持可选默认值，不破坏既有 Phase 1–4 OpenAPI v1 客户端、Python/TS SDK 及离线发行包。
