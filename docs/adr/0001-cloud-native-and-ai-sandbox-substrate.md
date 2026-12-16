# ADR-0001：将 basalt 定位为云原生与 AI 沙箱的共同基础底座

- **状态**：已采纳（Accepted）
- **日期**：2026-12-02
- **延续自**：[统一容器与沙箱架构设计](../specs/2026-11-30-unified-container-sandbox-design.md)
- **配套路线图**：[Phase 2–4 长期架构路线图与技术设计](../specs/2026-12-02-phase2-to-phase4-roadmap-design.md)

---

## 背景（Context）

截至首版（Phase 1，基线提交 `d583bb9`），`basalt` 已将经典 Linux 容器运行时与多租户 AI 沙箱整合到同一个 Go 1.25 代码库中，形成了统一且经多轮安全审计验证的运行时基线：

- **强隔离原语**：默认 Linux 用户命名空间 + IPC 隔离、Moby v28.0.1 白名单 Seccomp（`SECCOMP_FILTER_FLAG_TSYNC`）、全线程能力清零 + `0711` 密封 `memfd` 受限 `exec`、基于独立从属 UID 与 `MOUNT_ATTR_IDMAP` 的命名卷隔离、XFS 项目硬配额、Landlock LSM 回退、Firecracker 无 `systemd` PID 1 + `SCM_RIGHTS` 刷盘封盘。
- **网络与凭据安全**：默认断网、Policy-as-Code 域名白名单、带 SNI 校验的宿主出口代理、零明文密钥入沙箱的每会话临时 CA 凭据注入代理。
- **AI 沙箱高阶能力**：可写 OCI 根盘与受控装包、Forkable Sandbox（含跨节点 3-way merge）、Warm Pool + `SandboxClaim`（Linux arm64 命中 P50 `45.2 ms`）、租户隔离 `CacheMounts`、增量 Delta Stage 同步、MCP Streamable HTTP / stdio、Python 与 TypeScript SDK。

随着后续演进涉及异步 PTY、Preview URL、多层 OCI OverlayFS、Firecracker 内存快照、OCI Runtime / containerd shim / Kubernetes 对接以及 Apple Silicon `Go vz` 产品化，项目必须明确长期架构定位，避免云原生能力与 AI 沙箱能力在代码库中演变成两套彼此割裂的维护负担。

---

## 决策（Decision）

**将 `basalt` 建设为云原生工作负载与 AI 智能体沙箱的共同运行时基础底座（Common Foundational Substrate）**，并围绕以下三项核心原则推进后续所有阶段：

### 1. 采用四层“共享底座内核 + 双标准接入面”架构

```mermaid
flowchart TB
  subgraph CN["云原生接入面 (Cloud-Native Surface)"]
    OCI["OCI Runtime Spec<br/>create / start / state / kill / delete"]
    SHIM["containerd-shim-basalt-v2<br/>Kubernetes RuntimeClass + CNI + CSI"]
    K8S["K8s agent-sandbox CRD 适配<br/>Template / WarmPool / Claim"]
  end

  subgraph AI["AI 沙箱接入面 (AI Sandbox Surface)"]
    API["Cluster HTTP API + OpenAPI 3.1<br/>Python / TS / Go SDK + 远程 CLI"]
    MCP["MCP Server (Streamable HTTP / stdio)<br/>流式 exec / 异步 PTY / sandbox:// 资源"]
    AIOP["AI 专属原语<br/>WarmPool / Fork-Merge / Preview URL / 内存快照"]
  end

  subgraph SUB["统一运行时底座内核 (100% 共享，零上层依赖)"]
    DRV["统一生命周期契约<br/>internal/driver (Mode / Spec / Capabilities)"]
    IMG["统一镜像与存储引擎<br/>多层 OverlayFS + IDMAP / ext4 / Lazy Pull / XFS Quota / CacheMounts"]
    ISO["统一安全与网络引擎<br/>Policy-as-Code / Allowlist Seccomp+TSYNC / 零明文凭据代理 / 命名卷 IDMAP"]
    PROC["统一进程与交互引擎<br/>internal/procman: 异步进程 / PTY / 有界环形缓冲 / 断线重连"]
  end

  subgraph BACK["多后端执行层 (Execution Backends)"]
    B1["container 后端<br/>Linux userns + OverlayFS + cgroup v2 + Landlock (Rootful/Rootless)"]
    B2["microvm 后端<br/>Linux Firecracker KVM (+内存快照/UFFD) & macOS Go vz"]
    B3["native 后端<br/>macOS Seatbelt (轻量本地开发)"]
  end

  CN --> DRV
  AI --> DRV
  DRV --> IMG
  DRV --> ISO
  DRV --> PROC
  IMG --> BACK
  ISO --> BACK
  PROC --> BACK
```

### 2. 用自动化门禁锁死两条“防分叉”架构铁律

1. **底座内核零上层依赖**：`internal/core/*`、`internal/image/*`、`internal/policy/*`、`internal/egress/*`、`internal/procman/*`、`internal/driver/*` **严禁**反向引入 Kubernetes、containerd、PostgreSQL 或 MCP 依赖；该红线由 CI 中的 `tests/TestCoreDependencyBoundaries` 与 `tests/TestBinaryDependencyBoundaries` 持续强制校验。
2. **一套执行底座，两种编排形态**：
   - **独立轻量形态（Standalone）**：保留内置 PostgreSQL 控制面 + HTTPS API / MCP / SDK，满足单机、私有化小集群与独立 AI 平台开箱即用；
   - **云原生集群形态（Kubernetes）**：通过 `containerd-shim-basalt-v2` 注册 `RuntimeClass`（同时提供 `basalt-container` 与 `basalt-microvm`），直接复用 Kubernetes 的调度、CNI 网络、CSI 存储与探针，并在其上对接 `agent-sandbox` CRD 提供 WarmPool / Claim / Fork。

### 3. 按“共享依赖最优序”推进演进

所有同时服务云原生与 AI 沙箱的底层原语优先沉淀进共享内核，再向上暴露双接入面，避免重复实现：

- **Phase 2**：先补齐**直挂多层 OCI OverlayFS + `MOUNT_ATTR_IDMAP`**、**统一 `internal/procman`（异步进程 + PTY）**、**策略打通 `ModeService` + 认证 Preview URL**、以及 **OpenAPI 3.1 + 远程集群 CLI**；
- **Phase 3**：基于 Phase 2 的共享原语，向上接入 **OCI Runtime Spec + `containerd-shim-basalt-v2`**（免重复写镜像展开与 PTY），向下打通 **Firecracker 内存快照（`pause`/`resume`）+ UFFD 评估**、**Rootless 常驻服务**与 **`LayerProvider` 按需拉取评估**；
- **Phase 4**：将已验证的 **Apple Silicon `Go vz` 原型**产品化为正式 `--driver microvm`（CGO 隔离在独立 helper 进程），并完善 **K8s `agent-sandbox` CRD 适配、控制面 `LISTEN/NOTIFY` 热备、租户计量、OpenTelemetry 与 CDI GPU 调度**。

---

## 备选方案与权衡（Alternatives Considered）

| 备选方案 | 放弃原因 |
| --- | --- |
| **拆分为独立的“容器项目”与“AI 沙箱项目”** | 镜像解析、OverlayFS、Seccomp 白名单、凭据代理、进程与 PTY 管理高度重合，拆分会导致安全修复与内核兼容双倍成本且极易漂移。 |
| **只做 Kubernetes RuntimeClass，放弃独立 PostgreSQL 控制面** | 会失去单机/小团队私有化 AI 沙箱零 K8s 依赖的开箱体验，也会削弱离线发行包与本地开发/CI 流水线的连贯性。 |
| **只做 AI 沙箱，不做 OCI / containerd / Kubernetes 标准对接** | 会将项目局限在私有控制面内，无法进入现有云原生集群，迫使项目重复造 CNI、CSI、服务发现与大规模编排的轮子。 |

---

## 影响与风险管控（Consequences）

### 正向收益
- **安全加固一次落地、全场景生效**：任何隔离、Seccomp、挂载校验或镜像解包加固同时保护经典容器、K8s Pod 与 AI 沙箱。
- **零重复核心引擎**：`internal/procman` 同时服务 AI 沙箱 PTY/MCP、`basalt exec -it` 与 `containerd-shim` Pod exec；多层 IDMAP OverlayFS 同时加速 K8s Pod 与 AI 沙箱冷启动。
- **本地开发与生产一致**：同一套 `basalt-guest` 与 OCI 镜像管线贯穿 Linux Firecracker KVM、Linux Container 与未来 Apple Silicon `Go vz`。

### 需要持续管控的风险
- **边界腐化风险**：随着 K8s/containerd 代码引入，需在 `tests/` 中持续扩展依赖门禁，防止上层依赖渗入底座。
- **跨平台构建复杂性**：macOS `Go vz` 依赖 CGO 与 Apple `com.apple.security.virtualization` entitlement，必须通过独立 `cmd/basalt-vz-helper` 子进程隔离，确保主 `basalt` 二进制维持 `CGO_ENABLED=0` 静态构建。
- **内存快照安全边界**：Firecracker 内存快照严禁跨租户复用带密钥或租户数据的内存态；恢复时必须由 Guest 强制注入宿主新熵（`RNDADDENTROPY`）、推进单调缓存序号并重建临时凭据代理 CA。
