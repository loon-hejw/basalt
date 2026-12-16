# Phase 4 实施计划：macOS VZ 正式驱动、K8s 编排与控制面高可用、计量与 GPU 调度

Phase 4 在 [Phase 3 实施计划](2026-12-03-phase3-implementation.md) 落地 OCI/containerd shim、Firecracker 内存快照与 Rootless 服务之后，完成跨平台产品化、Kubernetes 沙箱编排与控制面高可用、生产级计量追踪与异构算力接入，最终形成面向个人开发机、独立中小集群与大规模 Kubernetes 集群的统一运行时发行体系。[ADR-0001](../adr/0001-cloud-native-and-ai-sandbox-substrate.md) · [Phase 2–4 长期路线图](../specs/2026-12-02-phase2-to-phase4-roadmap-design.md) · [macOS microVM 评估](../specs/2026-12-01-macos-microvm-evaluation.md)

| 里程碑 | 合入顺序 | 公开入口 |
| --- | --- | --- |
| 4.1 Apple Silicon `Go vz` 正式驱动 | 独立合入；不依赖 K8s 或控制面热备 | macOS `basalt sandbox --driver microvm`、macOS 集群 Worker |
| 4.2 K8s `agent-sandbox` 控制器与控制面热备 | K8s CRD 依赖 Phase 3.2 `RuntimeClass`；控制面热备可独立先行 | `Sandbox`/`SandboxTemplate`/`SandboxWarmPool`/`SandboxClaim` CRD、多副本控制面 |
| 4.3 租户计量、OpenTelemetry 与 CDI GPU | 计量与 OTel 独立合入；GPU 调度依赖节点能力扩展 | `GET /v1/usage`、OTel 导出、CDI GPU 规格与配额 |
| 4.4 Podman / BuildKit 互操作与全栈门禁 | 在 4.1–4.3 收尾后执行总回归 | 互操作测试套件、`tests/depguard_test.go` 全二进制门禁 |

---

## 4.1 Apple Silicon `Go vz` 正式接入 `--driver microvm`

基于 [macOS microVM 评估](../specs/2026-12-01-macos-microvm-evaluation.md) 的实测基线（Apple M3 Pro，启动至读出 Alpine 版本 P50 `364 ms`、RSS `110.3 MiB`、APFS `clonefile` 克隆 1 GiB 磁盘 `3 ms`），将原型产品化为 macOS 正式 `--driver microvm` 后端（保留现有 Seatbelt `--driver native` 供轻量本机工具链使用）。

### CGO 隔离边界

- **`cmd/basalt-vz-helper/`（`//go:build darwin && cgo`）**：将 `github.com/Code-Hex/vz/v3` 与 Virtualization.framework 绑定严格隔离在独立 helper 二进制中，由主进程通过私有 Unix socket / 匿名管道控制生命周期与 vsock 通道；
- 主 `basalt` 二进制继续保持 **`CGO_ENABLED=0`** 纯 Go 构建，确保 [depguard_test.go](../../tests/depguard_test.go) 中跨平台静态依赖边界不退化。

### 完整能力对齐（`internal/driver/microvm/vm_darwin.go`）

- **Supervisor 与磁盘租约**：接入现有 `writer.lock`/`branch.lock`、持久化状态机与异常重启恢复，通过 `basalt-guest` PID 1 的 `POWER_OFF` 停机协议确保断电前只读重挂与刷盘应答；
- **存储与 Fork**：使用 APFS `clonefile` 实现 1 GiB 可写系统盘与 `fork` 毫秒级零拷贝克隆，复用既有只读/可写 OCI ext4 镜像构建器（`internal/image/ext4`）与 3-way `merge`；
- **网络、交互与集群**：打通宿主 `egress` 代理与凭据注入、Phase 2.2 异步进程/PTY、Phase 2.3 Preview 转发，并在 macOS Worker 节点上报 `microvm` 能力（含 `writable_root`、`fork`、`processes`、`preview`）。

### 签名、公证与发布验收

- 发布流水线为 `basalt-vz-helper` 注入 `com.apple.security.virtualization` entitlement，执行签名、Apple 公证与 `codesign --verify --strict` 校验，并验证覆盖升级后 entitlement 不丢失；
- **验收门槛**：macOS 14+ Apple Silicon 本机与集群 macOS Worker 通过 `--driver microvm` 跑通 Alpine/Ubuntu OCI 启停、断电持久化、`--policy` 域名与凭据注入、异步 PTY、Preview 与 `fork`/`merge`；镜像已缓存时冷创建至首条命令完成 **P50 `< 500 ms`**。

---

## 4.2 Kubernetes `agent-sandbox` 控制器与控制面高可用

### Kubernetes `agent-sandbox` CRD 控制器（`cmd/basalt-k8s-controller/`）

- 独立可执行文件实现 `Sandbox`、`SandboxTemplate`、`SandboxWarmPool`、`SandboxClaim` 四组 CRD 控制器（对齐 `kubernetes-sigs/agent-sandbox` 语义），底层调度至 Phase 3.2 注册的 `RuntimeClass`（`basalt-microvm` 或 `basalt-container`）；
- 将 `Policy`、`CacheMounts`、`Preview` 与凭据引用映射为标准的 ConfigMap / Secret / Pod 注解，保持与独立控制面一致的规格语义与安全红线；
- 独立代码边界：所有 `k8s.io/*` 与 `sigs.k8s.io/controller-runtime` 依赖仅存在于 `cmd/basalt-k8s-controller/` 及其私有子包，不进入任何共享运行时包。

### 独立 PostgreSQL 控制面热备高可用（`internal/cluster/store.go`、`server.go`）

- **跨实例事件唤醒**：在 `store.go` 中引入 PostgreSQL `LISTEN/NOTIFY`（按 schema 命名通道），任务提交、状态迁移、节点心跳与认领变更后发送轻量通知；数据库行状态继续作为唯一真相源，保留低频兜底 rescan；
- **主备热切换**：多副本控制面共享同一 PostgreSQL schema：
  - 活跃主节点持有会话级 advisory leader 锁（`19021`）并维持周期性心跳；
  - 备节点正常响应 `/healthz`（`/readyz` 区分 standby/active 角色）并持续监听主锁释放；
  - 主节点进程 `SIGKILL` 或数据库会话断开时，备节点在 **`< 5s`** 内获取 leader 锁并无缝接管对账循环与 Warm Pool 维护；
- **分区故障恢复加固**：细化控制面与 Worker 失联期间的状态收敛规则，结合 Worker 侧 `writer.lock` 与控制面条件 `UPDATE ... WHERE node_id=$x AND state=$y`，杜绝网络分区恢复后的脑裂双写或重复派发。

### 4.2 验收

- **控制面故障切换混沌测试**：两副本控制面 + 两台 Worker + 共享 PostgreSQL，运行中的异步 PTY 会话、Warm Pool 认领与并发创建期间对主控节点执行 `SIGKILL`，验证备节点 **`< 5s`** 接管、在途任务零丢失、零重复执行；
- **K8s CRD 验收**：在 Kind/K3s 集群通过 `SandboxTemplate` + `SandboxWarmPool` 预热实例，提交 `SandboxClaim` 命中暖池并验证 TTL 到期后 Pod 与底层资源自动回收。

---

## 4.3 租户计量、OpenTelemetry 与 CDI GPU 调度

### 不可变租户计量事件流（`internal/metering/`）

- 在 PostgreSQL 新增 `lksb_usage_events` 表（并支持可选 JSONL / Webhook 导出），按 `(tenant, owner, sandbox_id, driver, event_type, seq)` 幂等记录生命周期关键节点（`started`、`paused`、`resumed`、`stopped`、`deleted`）与聚合用量：
  - `vcpu_seconds`、`mem_mib_seconds`、`disk_gib_hours`、`egress_bytes` 与依赖缓存占用；
- 控制面暴露受控查询接口 `GET /v1/usage`（支持按租户/时间窗分页查询），同步纳入 [OpenAPI 3.1.1](../openapi.yaml) 与路由一致性测试。

### OpenTelemetry 分布式追踪

- 默认关闭、按 `OTEL_EXPORTER_OTLP_ENDPOINT` 按需开启；
- 在控制面 HTTP API、Worker mTLS RPC 与 `basalt-guest` vsock HTTP 之间透传 W3C `traceparent` 头，完整串起 `claim -> bind -> boot -> exec -> preview -> merge` 全链路耗时拆解；
- OTel SDK 仅在入口与控制面层装配，不污染 `internal/core/*` 与共享运行时内核。

### CDI GPU 调度（`container` 后端）

- 节点能力报告（`internal/cluster/model.go`）扩展 `gpus` 字段（型号、显存 MiB、CDI 设备 ID 列表及剩余可分配卡数）；
- `container` 后端解析宿主机 `/etc/cdi/*.json` 规范，以受控设备节点与只读驱动库映射方式挂载 GPU（**绝不退化为 `--privileged`**），保留既有 userns、Seccomp 白名单与磁盘配额；
- 调度器实现按卡独占预留与租户 GPU 配额准入；MicroVM 的 VFIO GPU 直通受 IOMMU 分组与冷迁移限制，作为独立硬件专项评估记录。

---

## 4.4 Podman / BuildKit 互操作与全栈依赖门禁

- **OCI 镜像与构建互操作（`sandbox/tests/interop-oci.py`）**：
  - 验证 `podman save --format oci-archive` 与 `buildctl build --output type=oci` 生成的标准 OCI 归档导入 `basalt` 后，在经典容器、多层 OverlayFS、MicroVM 与 K8s shim 下运行结果一致；
  - 验证 `basalt` 导出的镜像与构建产物可被 Podman 与 BuildKit 正常加载消费。
- **全栈依赖门禁扩展（`tests/depguard_test.go`）**：
  - 将 `cmd/containerd-shim-basalt-v2`、`cmd/basalt-k8s-controller`、`cmd/basalt-vz-helper`、`internal/ocispec` 与 `internal/metering` 全部纳入自动化依赖边界测试，确保持久守住 [ADR-0001](../adr/0001-cloud-native-and-ai-sandbox-substrate.md) 的四层隔离红线。

---

## 4.5 Phase 4 联合验收与发布检查清单

| 检查项 | 验收环境 | 通过标准 |
| --- | --- | --- |
| 4.1 macOS `Go vz` 正式驱动 | Apple Silicon macOS 14+（已签名/公证 helper） | OCI 启停、持久化、egress 凭据、PTY、Preview、`fork`/`merge` 全通；缓存镜像冷创建 P50 `< 500 ms`；主 CLI 维持 `CGO_ENABLED=0` |
| 4.2 K8s 控制器 & 控制面热备 | Kind/K3s 集群；两副本控制面 + 两台 Worker + PostgreSQL | 强杀主控 `< 5s` 切换零丢单；K8s `SandboxWarmPool`/`SandboxClaim` 全生命周期自动回收 |
| 4.3 计量 / OTel / CDI GPU | PostgreSQL + OTLP Collector + 带 CDI GPU 的 Linux Worker | `GET /v1/usage` 幂等准确；全链路 Trace 完整；GPU 容器非 `--privileged` 正常调用显卡且释放无泄漏 |
| 4.4 互操作与架构门禁 | Linux CI + Podman + BuildKit | `interop-oci.py` 双向兼容通过；`go test -v ./tests` 全绿；`openapi.yaml` 路由一致 |
