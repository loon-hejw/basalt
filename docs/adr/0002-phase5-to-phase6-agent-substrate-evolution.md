# ADR-0002：面向下一代 AI 智能体与云原生工作负载的 Phase 5–6 演进决策

- **状态**：已采纳（Accepted）
- **日期**：2026-12-04
- **延续自**：[ADR-0001：将 basalt 定位为云原生与 AI 沙箱的共同基础底座](0001-cloud-native-and-ai-sandbox-substrate.md)
- **配套设计**：[Phase 5–6 演进架构与技术设计](../specs/2026-12-04-phase5-to-phase6-evolution-design.md)
- **配套计划**：[Phase 5 实施计划](../plans/2026-12-04-phase5-implementation.md) · [Phase 6 实施计划](../plans/2026-12-04-phase6-implementation.md)

---

## 背景（Context）

截至 2026-12-04，Phase 1–4 的核心底座与双接入面代码及本地单元测试已落地：

- **共享底座内核**：多层 OCI OverlayFS + `MOUNT_ATTR_IDMAP`、统一异步进程与 PTY 引擎（`internal/procman`）、认证 Preview 网关（`internal/preview`）、Policy-as-Code 出口白名单与零明文临时 CA 凭据代理（`internal/egress`）、`LayerProvider` / eStargz 校验按需拉取（`internal/registry/lazylayer`）、CDI v0.6–v0.8 非特权设备规格解析（`internal/driver/cdi`）、以及跨全模块强制执行的依赖边界门禁（`tests/depguard_test.go`）。
- **多后端与双编排面**：Linux 容器（Rootful / Rootless）、Firecracker KVM（含内存快照与 UFFD 原型）、Apple Silicon `Go vz`（独立 CGO `cmd/basalt-vz-helper`）、OCI Runtime + `cmd/containerd-shim-basalt-v2`、K8s `cmd/basalt-k8s-controller`（`sigs.k8s.io/agent-sandbox`）、以及 PostgreSQL `LISTEN/NOTIFY` 热备控制面与不可变计量/OTel。

与此同时，2025–2026 年开源 AI 沙箱（以 **E2B**、**Microsandbox**、**OpenSandbox** 为代表）与云原生容器运行时呈现出清晰的收敛趋势，对照暴露出 `basalt` 下一阶段最关键的 4 个能力缺口：

1. **状态恢复速度与多代分支能力不足**：当前 Firecracker 内存恢复在 `File` 后端上实测 P50 为 `1,509.32 ms`（见 [2026-12-03-firecracker-resume-arm64.jsonl](../../sandbox/tests/benchmarks/2026-12-03-firecracker-resume-arm64.jsonl)），距 `< 150 ms` 门禁仍有数量级差距；且仅支持单代 `pause`/`resume`，缺少命名检查点（`checkpoint`）、任意点回滚（`rewind`）、内存级 `fork` 与 WarmPool 内存基线（`snapshot_memory: true`）。
2. **本地优先（Local-First）与云端同构体验仍偏重**：开发者在单机/笔记本上缺少一份声明式 `Sandboxfile` 贯通本地（macOS `Go vz` / Linux Rootless）与云端模板；Python/TS SDK 尚只能连接远程 HTTPS 控制面，无法本地直连零改动切换。
3. **K8s 强隔离 `RuntimeClass` 尚未完全闭环**：`cmd/containerd-shim-basalt-v2` 已放行 `basalt-microvm-oci` 入口，但独立的 Firecracker Pod VM 运行时二进制（CNI TAP/virtio-net + 多容器 Guest 组 + CSI Block）尚未落成。
4. **高阶 Agent 负载与企业治理能力尚待补齐**：面向全栈/多模态 Agent 的有状态 Code Interpreter、Browser-Use/Desktop、MicroVM 内受控容器（Safe DinD）、只读 OCI Image Volume、以及 L7 细粒度出口治理与实机 CDI GPU/TEE 能力尚未产品化。

---

## 决策（Decision）

**有选择地吸收 E2B、Microsandbox 与 OpenSandbox 经过验证的核心产品能力，将其分两阶段（Phase 5 → Phase 6）融入 [ADR-0001](0001-cloud-native-and-ai-sandbox-substrate.md) 既有的四层共享底座架构，同时严守三条不可退让的边界红线。**

### 1. 对标吸收与克制边界

| 参考对象 | 吸收进入 `basalt` 的能力 | 明确不照搬的部分 |
| :--- | :--- | :--- |
| **E2B** | UFFD `< 150 ms` 内存恢复、WarmPool `snapshot_memory: true` 预烘焙内存基线、命名 `Checkpoint` / `Rewind` / 内存级 `Fork` | 不照搬私有、绑定单一云控面的强耦合架构；坚持 OCI 原生镜像与独立/K8s 双编排形态 |
| **Microsandbox** | 声明式 `Sandboxfile`、`basalt sandbox up` 零配置单机体验、Python/TS SDK 本地/集群统一传输抽象、开箱即用 MCP Tool Bundle | 不引入 Rust/`libkrun` 割裂 Go 技术栈；维持主二进制 `CGO_ENABLED=0` 与独立 `vz-helper` 隔离 |
| **OpenSandbox** | 多模态 Agent 套件（Stateful Code Interpreter、Browser-Use CDP、Desktop noVNC）、L7 细粒度出口治理与凭据托管、K8s 双 `RuntimeClass` 真可插拔 | 不引入独立 Python/FastAPI 编排面，不将浏览器/解释器逻辑写入底座内核或 `basalt-guest` |

### 2. 三条不可突破的架构守则

1. **底座内核零上层依赖红线不变**：新增的 `internal/sandboxfile`、`internal/egress` L7 规则、`internal/image` Image Volume 等共享能力均不得引入 `k8s.io/*`、`containerd`、`ttrpc`、`vz`、`otel` 或 `internal/cluster`，持续由 [depguard_test.go](../../tests/depguard_test.go) 在 CI 中锁死。
2. **多模态能力严格停留在“标准 OCI 模板 + 协议网关”层**：Code Interpreter、Browser-Use（CDP）、Desktop（noVNC）一律作为标准 OCI 模板交付，复用 `internal/procman` 与带租户鉴权的 `internal/preview` 网关暴露，确保 `basalt-guest` 与核心运行时保持极简与低攻击面。
3. **单技术栈的本地—云端同构**：同一份 `Sandboxfile`、同一套 `Policy` 与凭据模型、同一套 Python/TS SDK，无需改业务代码即可在 macOS `Go vz` / Linux Rootless、独立 PostgreSQL 集群与 Kubernetes `agent-sandbox` 之间平滑迁移。

### 3. Phase 5–6 演进全景

```mermaid
flowchart LR
  P4["Phase 1–4 基线<br/>共享内核 + OCI/K8s/VZ 骨架"] --> P5["Phase 5<br/>速度 · 易用性 · K8s 强隔离闭环"]
  P5 --> P6["Phase 6<br/>多模态套件 · Safe DinD · L7/硬件治理"]

  subgraph P5S["Phase 5（核心底座打穿）"]
    M51["5.1 UFFD &lt;150ms + WarmPool 内存基线<br/>Checkpoint / Rewind / Memory Fork"]
    M52["5.2 Local-First 同构体验<br/>Sandboxfile + Local/Cluster SDK + MCP Bundle"]
    M53["5.3 basalt-microvm-oci Pod VM<br/>K8s 双 RuntimeClass (container + microvm)"]
  end

  subgraph P6S["Phase 6（生态负载与企业治理）"]
    M61["6.1 多模态沙箱套件（模板 + 网关）<br/>Code Interpreter / Browser CDP / Desktop noVNC"]
    M62["6.2 MicroVM 内 Safe DinD<br/>与只读 OCI Image Volumes"]
    M63["6.3 L7 出口治理 / Vault 凭据<br/>CDI GPU 实机执行 + TEE 接口预留"]
  end
```

---

## 备选方案与权衡（Alternatives Considered）

| 备选方案 | 放弃原因 |
| :--- | :--- |
| **引入 `libkrun` 替代 macOS `Go vz` 与 Linux Firecracker** | 引入 Rust/CGO 跨语言构建链路，破坏主二进制 `CGO_ENABLED=0` 静态交付与已有 Firecracker UFFD/Jailer 审计基线。 |
| **将浏览器/Jupyter/桌面服务内置进 `basalt-guest`** | 导致 Guest 体积膨胀、攻击面扩大，且破坏 `basalt-guest` 无状态、极简 PID 1 的安全模型。 |
| **放弃独立 `basalt-microvm-oci`，只用容器 `RuntimeClass` 跑 K8s** | 无法在 Kubernetes 集群内提供硬件级内核隔离，使 `basalt` 在多租户不可信 Agent 场景下被迫依赖外部 Kata/gVisor。 |

---

## 影响与风险管控（Consequences）

### 正向收益
- **形成差异化护城河**：同时具备“经典 OCI 容器 + K8s 双 `RuntimeClass` + 亚 150ms 状态化 AI 沙箱 + Local-First 同构体验”四个象限，避免与单一赛道的 E2B、Microsandbox 或 OpenSandbox 正面同质化竞争。
- **零重复核心投入**：Phase 5 的 `Checkpoint/Rewind` 直接复用 Phase 3.1 的 `OpQuiesce`/`OpPostRestore`；Phase 6 的多模态套件直接复用 Phase 2 的 `internal/procman` 与 `internal/preview`。

### 关键风险与缓解
- **内存 Fork 熵与密钥重播风险**：任何从内存快照派生出的新实例（含 WarmPool 内存认领与 Memory Fork）**必须**在放行用户流量前完成 `OpPostRestore`（注入 256-bit 宿主新熵 + `RNDRESEEDCRNG` + 校时 + 推进 `cacheSeq` + 轮换全新临时 CA），且禁止跨租户/跨 Owner 共享含租户数据的内存快照。
- **Safe DinD 权限越界风险**：MicroVM 内运行子容器严禁向宿主机暴露任何特权设备或宿主 socket，所有子容器受 Guest 内核边界与宿主 Firecracker/VZ 硬件边界双重约束。
- **L7 出口代理性能与隐私边界**：L7 路径/方法校验与脱敏仅在策略显式启用时生效，默认保持现有 SNI/域名级零解析直通，防止不必要的性能损耗与隐私越界。
