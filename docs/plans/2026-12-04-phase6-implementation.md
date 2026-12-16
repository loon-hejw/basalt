# Phase 6 实施计划：多模态沙箱套件、MicroVM 内 Safe DinD 与 L7/硬件治理

Phase 6 在 [Phase 5 实施计划](2026-12-04-phase5-implementation.md) 打通亚 150ms 状态快照、Local-First 同构体验与 K8s 强隔离 `RuntimeClass` 闭环之后，向上扩展多模态 Agent 工作负载套件（借鉴 OpenSandbox 的模板+网关解耦思路），并在容器与 MicroVM 两侧落地安全嵌套容器、只读 OCI Image Volumes、L7 细粒度出口治理与实机 CDI GPU/TEE 能力。[ADR-0002](../adr/0002-phase5-to-phase6-agent-substrate-evolution.md) · [Phase 5–6 演进设计](../specs/2026-12-04-phase5-to-phase6-evolution-design.md)

| 里程碑 | 合入顺序 | 公开入口 |
| --- | --- | --- |
| 6.1 多模态沙箱套件（Code Interpreter / Browser-Use / Desktop） | 独立合入；严格停留在模板与协议网关层，不改动内核 | `templates/{code-interpreter,browser,desktop}`、SDK `run_code`、认证 CDP/noVNC Preview 入口 |
| 6.2 MicroVM 内 Safe DinD 与只读 OCI Image Volumes | 依赖 Phase 3.4 `LayerProvider` 与 Phase 5 底座 | `SandboxSpec.image_volumes`、`Sandboxfile.image_volumes`、MicroVM 内 `basalt` 嵌套测试栈 |
| 6.3 L7 细粒度出口治理、CDI GPU 实机执行与 TEE 预研 | 与 6.1/6.2 并行 | `Policy.http_rules`、`CredentialProvider`（Vault 适配）、Linux 容器非特权 CDI GPU、TEE/VFIO 评估文档 |

---

## 6.1 多模态沙箱套件（模板 + 协议网关，内核零污染）

### Stateful Code Interpreter（`templates/code-interpreter/`、`sdk/`）

- 提供标准 Python/Node 有状态解释器 OCI 模板：内部运行轻量 REPL 常驻进程，通过现有 `internal/procman`（Phase 2.2）管理进程生命周期、有界输出流与异常重启；
- 在 Python / TypeScript SDK 提供薄封装 `run_code(sandbox_id, code, language="python")`，默认复用同一解释器会话的全局变量与已加载模块，并可与 Phase 5.1 内存检查点组合实现“预加载数据帧后秒级恢复与分叉”。

### Browser-Use 与 Desktop 沙箱（`templates/browser/`、`templates/desktop/`）

- **Browser-Use 模板**：封装精简无头 Chromium + Playwright，CDP 仅绑定 `127.0.0.1:9222`；通过既有认证 [internal/preview](../../internal/preview) 网关以 WebSocket 方式对外提供带短时效租户令牌的受控 CDP 入口；
- **Desktop / Computer-Use 模板**：封装 Xvfb + 轻量 WM + noVNC + 键鼠自动化辅助服务，同样经由认证 `preview` 网关暴露；
- **安全约束**：浏览器与桌面进程的所有出站流量强制经由宿主 `egress` 代理，严格服从 `Policy.Network`、`AllowDomains` 与零明文凭据注入，**绝不向 `internal/core/*`、`internal/driver/*` 或 `cmd/basalt-guest` 引入任何浏览器/GUI 依赖**。

### 6.1 验收

- **Code Interpreter 延迟门禁**：温态常驻解释器连续 50 次 `run_code` 执行 **P50 `< 15 ms`**，跨调用保留内存变量并在 `checkpoint`/`rewind` 后准确还原；
- **Browser / Desktop 安全验收**：通过 Playwright 连接认证 Preview CDP 入口完成页面渲染与截图；验证未认证请求、跨租户令牌及越权域名访问均被拒绝（403/407）；`tests/depguard_test.go` 验证核心与 Guest 二进制依赖零增长。

---

## 6.2 MicroVM 内受控容器（Safe DinD）与只读 OCI Image Volumes

### MicroVM 内受控容器（Safe DinD）

- 在 Firecracker 与 macOS `Go vz` 模板镜像中预置静态构建的 Linux `basalt` 二进制，支持 Agent 在 MicroVM 内部以 Rootless/受限容器方式拉起 PostgreSQL、Redis、MinIO 等集成测试依赖（`basalt run` / `basalt pipeline run`）；
- 验证 MicroVM 内子容器完全隔离在 Guest 内核与硬件虚拟化边界内，无任何宿主机 socket 或特权设备暴露，镜像拉取与出向流量受宿主 `egress` 代理审计。

### 只读 OCI Image Volumes（`internal/image/volume.go`、`internal/driver/`、`docs/openapi.yaml`）

- 在 `driver.Spec`、`Sandboxfile`、`internal/cluster/model.go` 与 `docs/openapi.yaml` 新增 `image_volumes: [{ image, mount_path, read_only: true }]`：
  - **Container 后端**：复用 [internal/image/provider.go](../../internal/image/provider.go)、[lower_linux.go](../../internal/image/lower_linux.go) 与 [lazylayer](../../internal/registry/lazylayer/layer.go)，将只读 OCI 制品以 IDMAP OverlayFS 或 eStargz 视图直接挂载，多个并发沙箱共享同一只读底层；
  - **MicroVM 后端**：将只读 OCI 制品物化为内容寻址的只读 ext4 磁盘（`virtio-blk` RO）附加到多个 MicroVM，实现应用镜像与 2–5 GiB 模型权重/工具链解耦。

### 6.2 验收

- **Safe DinD 端到端测试**：在 Firecracker 与 macOS `Go vz` 沙箱内通过 `basalt` 启动临时 Postgres + Redis 并跑通应用集成测试套件，验证宿主进程表、网络命名空间与文件系统零影响；
- **OCI Image Volume 验收**：将 2–5 GiB 只读模型/工具链制品同时挂载到 4 个并发沙箱（`container` 与 `microvm` 双后端），验证 SHA-256 完整性校验、只读不可篡改（写入返回 `EROFS`）且磁盘占用无 4 倍复制。

---

## 6.3 L7 细粒度出口治理、CDI GPU 实机执行与 TEE 预研

### L7 出口治理与动态凭据托管（`internal/egress/`、`internal/policy/`）

- 在 `policy.Policy` 扩展可选 `http_rules`（按主机名限制允许的 HTTP 方法与路径前缀，支持敏感响应/请求头脱敏与结构化审计日志）；默认不启用 L7 规则时保持现有低开销 SNI/域名直通；
- 抽象 `CredentialProvider` 接口，在保留静态密钥配置的基础上，新增外部 Vault / STS 动态短时效凭据签发适配器（在会话启动与 `OpPostRestore` 恢复时动态续签，继续保证沙箱内零明文密钥）。

### CDI GPU 实机容器执行（`internal/driver/cdi/`、`internal/driver/container/isolation/`、`internal/ocispec/`）

- 将 Phase 4.3 已建成的 [internal/driver/cdi/cdi.go](../../internal/driver/cdi/cdi.go) 接入 Linux 容器实际挂载链路：在非特权 `userns` 容器启动前解析分配的 CDI 设备 ID，仅创建声明的 `/dev/*` 设备节点、设置对应设备 cgroup 白名单并以 `ro,nosuid,nodev` 绑定挂载驱动用户态库（仍 fail-closed 拒绝一切 CDI hook 与可写宿主挂载）；
- Linux Worker 心跳探测节点真实 CDI 设备列表并上报 `allocatable_gpus`，控制面基于 `lksb_tasks` 维护每张物理 GPU 卡的排他租约与租户 `max_gpus` 配额。

### MicroVM VFIO GPU 与机密计算（CoCo / TEE）预研

- 在 `internal/driver/microvm` 梳理 `PCIDevice`（VFIO GPU）与 `ConfidentialBackend`（AMD SEV-SNP / Intel TDX）驱动接口边界，产出实机评估报告归档至 `docs/specs/`，为后续阶段提供 Go/No-Go 依据。

### 6.3 验收

- **L7 出口与凭据验收**：配置 `GET /v1/models` 放行与 `DELETE /*` 拒绝规则，验证放行/拦截状态码、审计日志字段完整且不包含任何明文凭据；Vault 模拟服务验证恢复后凭据自动轮换；
- **CDI GPU 实机验收**：在具备 NVIDIA GPU 与 `/etc/cdi/nvidia.json` 的 Linux 节点上，非特权容器成功运行 `nvidia-smi` / CUDA 冒烟用例；双租户并发申请超出节点物理卡数或 `max_gpus` 配额时被排他调度器拒绝或排队，且绝不出现两沙箱误绑同一物理卡；
- **全仓门禁**：`go vet ./...`、`GOOS=linux go vet ./...`、`tests/depguard_test.go`、Python/TS SDK 与全量互操作测试全部通过。
