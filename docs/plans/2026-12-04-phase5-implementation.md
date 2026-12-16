# Phase 5 实施计划：内存快照工程化、Local-First 同构体验与 MicroVM Pod VM 闭环

Phase 5 在 Phase 1–4 共享底座基础上，吸收 E2B 的亚 150ms 状态化内存快照与分支体验、Microsandbox 的零运维 Local-First 同构开发体验，并补齐面向 Kubernetes `agent-sandbox` 的强隔离 `basalt-microvm-oci` Pod VM 闭环。[ADR-0002](../adr/0002-phase5-to-phase6-agent-substrate-evolution.md) · [Phase 5–6 演进设计](../specs/2026-12-04-phase5-to-phase6-evolution-design.md) · [Phase 4 实施计划](2026-12-03-phase4-implementation.md)

| 里程碑 | 合入顺序 | 公开入口 |
| --- | --- | --- |
| 5.1 UFFD `< 150 ms`、WarmPool 内存基线与 `Checkpoint / Rewind / Memory Fork` | 可独立先行；基于现有 Phase 3.1 `pause`/`resume` 演进 | `POST/GET /v1/sandboxes/{id}/checkpoints`、`/rewind`、`/fork?from_checkpoint=...`、`SandboxTemplate.snapshot_memory` |
| 5.2 Local-First 同构体验（`Sandboxfile` + 本地 SDK + MCP Tool Bundle） | 与 5.1 并行；不依赖 K8s 或控制面 | `Sandboxfile`、`basalt sandbox up/down/build-template`、Python/TS SDK `local` 模式、`basalt sandbox mcp` |
| 5.3 `basalt-microvm-oci` Pod VM | 独立合入；对接 Phase 3.2 `containerd-shim-basalt-v2` 与 Phase 4.2 K8s 控制器 | `basalt-microvm-oci` 二进制、K8s `RuntimeClass: basalt-microvm` |

---

## 5.1 UFFD `< 150 ms`、WarmPool 内存基线与 `Checkpoint / Rewind / Memory Fork`

### 性能调优（`internal/driver/microvm/uffd_linux.go`、`snapshot_linux.go`）

- **热页预取与异步填充**：在 `pageServer` 首次恢复时记录热点缺页偏移并落盘 `hotpages.bin`；后续同基线恢复时先按热点列表后台批量执行 `UFFDIO_COPY`（与按需缺页并发协作），减少前 5 秒同步缺页尾延迟。
- **本地缓存与零拷贝磁盘**：将高频检查点的 `memory`/`state` 钉选至节点本地 NVMe `JailBase/.checkpoints/`（带 SHA-256 校验，失配自动回退共享存储）；在 XFS/btrfs 上对 `root.ext4` 使用 `reflink` 瞬时克隆。
- **可观测性指标**：在恢复日志与基准脚本中输出 `uffd_faults_first_5s`、`resume_ready_ms`、`resume_to_exec_ms` 与 `rss_after_5s_mib`。

### WarmPool 内存基线（`internal/cluster/pool.go`、`internal/driver/microvm/claim_linux.go`）

- 在 `SandboxTemplate` 中增加 `snapshot_memory: bool` 选项：
  - 模板预热在中性租户 `@basalt-warm-pool` 下创建无密钥、无租户数据的通用内存快照；
  - `POST /v1/sandboxclaims` 认领时从该基线通过 UFFD 恢复，放行前强制执行 `OpPostRestore`（`RNDADDENTROPY` 256-bit 新熵 + `RNDRESEEDCRNG` + `Settimeofday` + 推进 `cacheSeq` + 轮换全新临时 CA + 绑定租户 Workspace）。

### 多代检查点、`Rewind` 与内存级 `Fork`（`internal/cluster/memory.go`、`store.go`、`docs/openapi.yaml`）

- 新增 PostgreSQL 表 `lksb_checkpoints` 记录 `(id, sandbox_id, tenant, owner, name, parent_checkpoint, generation, memory_sha256, state_sha256, root_sha256, created_at)`。
- 新增并同步至 `docs/openapi.yaml`、Python/TS SDK 与远程 CLI：
  - `POST /v1/sandboxes/{id}/checkpoints`：静默冻结 → 落盘 → 恢复（保留当前会话继续运行），生成不可变命名检查点；
  - `GET /v1/sandboxes/{id}/checkpoints`：分页查询当前沙箱检查点列表；
  - `POST /v1/sandboxes/{id}/rewind`：回滚磁盘与内存态至指定检查点，严格校验归属与 SHA-256，并在恢复前执行 `OpPostRestore`；
  - `POST /v1/sandboxes/{id}/fork` 新增 `from_checkpoint` 与 `mode`（`disk` | `memory`）：从指定内存检查点并行分叉出最多 32 个独立子沙箱，每个分支独立注入新熵与临时 CA。

### 5.1 验收

- **Linux KVM 性能门禁（arm64 与 amd64）**：256 MiB / 1 GiB / 4 GiB 三档内存、50 轮连续恢复，**`Uffd` 后端从 `/resume` 到首个常驻 Python 进程读出内存变量 P50 `< 150 ms`、0 失败**，并将原始 JSONL 基准归档至 `sandbox/tests/benchmarks/`；
- **WarmPool 内存认领门禁**：`snapshot_memory: true` 模板认领 P50 `< 80 ms`，两个并发认领实例的 `/dev/urandom` 输出与临时 CA 证书 100% 独立；
- **分支与回滚验收**：验证 `exec` 写入内存/文件状态 → `checkpoint` → 破坏文件与变量 → `rewind` 完整还原 → `memory fork` 并行派生 4 个分支互不干扰；跨租户/跨 Owner 调用全部返回 404/403。

---

## 5.2 Local-First 同构体验：`Sandboxfile`、本地直连 SDK 与 MCP Tool Bundle

### 声明式 `Sandboxfile`（`internal/sandboxfile/`）

- 实现纯 Go 包 `internal/sandboxfile`（零上层依赖，纳入 `tests/depguard_test.go`）：
  - 解析并 fail-closed 校验 YAML/JSON `Sandboxfile`（拒绝未知字段、非法资源上限、不安全路径或策略冲突）；
  - 提供 `ToDriverSpec()`（本机驱动）与 `ToClusterTemplate()`（集群 `SandboxTemplate` / K8s CRD 导出）。

### 本地零配置 CLI（`internal/cli/sandbox_up.go`）

- 新增 `basalt sandbox up [Sandboxfile]`、`down`、`status`、`build-template`：
  - `driver: auto` 按平台自动选择最佳强隔离后端（macOS arm64 → `microvm (vz)`；Linux KVM → `microvm (firecracker)`；无 KVM Linux → `container` Rootless/Rootful）；
  - 无需 PostgreSQL 或 TLS 证书，基于 `$XDG_DATA_HOME/basalt`（Linux）或 `~/Library/Application Support/basalt`（macOS）管理本地状态与私有 Unix socket。

### Python & TypeScript SDK 本地/集群统一传输（`sdk/python/`、`sdk/typescript/`）

- 抽象 `Transport` 接口，补充 `LocalTransport`（通过本地 `basalt` 二进制的私有 Unix socket / JSON-RPC 桥接），提供 `Client.local(...)` / `BASALT_SERVER=local://`；
- 保证 `create`/`exec`/`exec_stream`/`process_*`/`read`/`write`/`checkpoint`/`rewind`/`fork`/`preview`/`remove` 在本地与远程集群模式下 API 签名、错误模型与返回格式一致。

### 一键 MCP Tool Bundle（`internal/tools/`、`internal/cli/`）

- 新增 `basalt sandbox mcp --from Sandboxfile`（支持 `stdio` 与本地 `Streamable HTTP`），直接将沙箱能力打包为标准 MCP 工具集（`exec`、`process_*`、`fs_*`、`preview`、`checkpoint`、`rewind`、`fork`），开箱接入 Claude Code、Cursor 等客户端。

### 5.2 验收

- **跨平台同构验收**：同一份 `Sandboxfile` 在 macOS Apple Silicon（`Go vz`）与 Linux（Firecracker/Rootless）上均可通过 `basalt sandbox up` 一键启动并执行 `--policy` 域名白名单与凭据注入，且 `build-template` 输出可直接被集群控制面加载；
- **SDK 双向一致性测试**：Python 与 TypeScript SDK 单元测试及集成测试同时覆盖 `local` 与 `cluster` 两种传输模式；
- **MCP 端到端测试**：通过标准 MCP 客户端连接 `basalt sandbox mcp`，完成代码执行、后台服务 Preview、检查点与回滚全链路。

---

## 5.3 `basalt-microvm-oci` Pod VM 与 K8s 双 `RuntimeClass` 闭环

### Pod VM 运行时实现（`cmd/basalt-microvm-oci/`、`internal/ocispec/`、`cmd/basalt-guest/`）

- 新增 Linux 独立二进制 `cmd/basalt-microvm-oci/`（在 `Makefile` 的 `build-linux` 与 `containerd-shim` 流程中同目录构建，与 `cmd/containerd-shim-basalt-v2/main_linux.go` 已预留的 `basalt-microvm-oci` 入口对接）：
  - **PodSandbox 生命周期**：识别 CRI `sandbox` 注解启动单 Pod Firecracker KVM 实例与 `basalt-guest`，维持独立 `jail`、`writer.lock` 与 vsock 控制面；
  - **多容器工作负载组**：在 `basalt-guest` 内扩展多容器槽位管理，同 Pod 内的 `initContainers` 与业务 `containers` 在 Guest 内各自拥有独立 cgroup v2、只读/可写 rootfs 与受限能力集，共享 Pod 网络与 IPC；
  - **CNI 网络桥接**：在 containerd 传入的 Pod netns 中配置 TAP 设备并接入 Firecracker `virtio-net`，自动同步 Pod IP/路由/DNS，兼容 Flannel/Calico/Cilium；
  - **CSI 存储映射**：将 `volumeMode: Block` PVC 直挂为 `virtio-blk`，`emptyDir` 与 `projected` 卷以受限方式注入目标容器路径，拒绝任何 `hostPath` 与特权设备；
  - **策略注解贯通**：解析 `cmd/basalt-k8s-controller` 校验后的 `basalt.io/policy`、`basalt.io/cache-mounts`、`basalt.io/preview-ports` 注解并应用到 Pod VM。

### 5.3 验收

- **合规与边界门禁**：通过 `runtime-tools` 核心生命周期与隔离合规测试；`tests/depguard_test.go` 扩展覆盖 `cmd/basalt-microvm-oci` 与 `internal/sandboxfile`，确认零上层依赖泄漏；
- **K3s / Kind 双 `RuntimeClass` E2E**：在同一集群内分别使用 `RuntimeClass: basalt-container` 与 `RuntimeClass: basalt-microvm` 运行多容器 Pod（含 CNI 互通、Block CSI PVC 持久化与 `agent-sandbox` `SandboxWarmPool` / `SandboxClaim` 认领与 TTL 回收），并验证跨 Pod 与宿主内核隔离。
