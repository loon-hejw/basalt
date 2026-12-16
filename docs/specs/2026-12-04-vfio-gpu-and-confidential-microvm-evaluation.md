# MicroVM VFIO GPU 直通与机密计算（CoCo / TEE）技术评估

- **日期**：2026-12-04
- **关联决策**：[ADR-0002：Phase 5–6 演进决策](../adr/0002-phase5-to-phase6-agent-substrate-evolution.md) · [Phase 6 实施计划](../plans/2026-12-04-phase6-implementation.md)
- **接口定义**：[internal/driver/microvm/hardware.go](../../internal/driver/microvm/hardware.go)

---

## 1. 背景与目标

`basalt` 的容器驱动已通过 [internal/driver/cdi](../../internal/driver/cdi/cdi.go) 支持非特权 CDI GPU 挂载与集群排他配额调度。对于需要**硬件虚拟化内核隔离 + GPU 算力**或**防宿主机/云厂商窥探内存与模型权重（Confidential Computing）**的高安全场景，本评估梳理 MicroVM 层引入 VFIO GPU 与硬件 TEE（AMD SEV-SNP / Intel TDX）的技术路径与约束边界。

---

## 2. VMM 能力对比：Firecracker vs Cloud Hypervisor / QEMU

| 维度 | Firecracker（当前主力） | Cloud Hypervisor | QEMU `microvm` / `q35` |
| :--- | :--- | :--- | :--- |
| **冷启动与内存开销** | 极低（`< 100 ms`、最小攻击面） | 低（Rust VMM，支持 VirtIO + VFIO） | 中（需裁剪设备模型） |
| **VFIO PCIe GPU 直通** | **不支持**（无完整 PCIe/MMIO 大 BAR 映射与 IOMMU 透传） | **原生支持**（VFIO PCIe + 64-bit MMIO BAR） | **原生支持** |
| **AMD SEV-SNP / Intel TDX** | **不支持** | 支持 TDX / SEV-SNP 演进中 | **最成熟**（Kata CoCo 主流后端） |
| **UFFD 内存快照与热恢复** | **原生支持**（已落地） | 支持快照（非 TEE 态） | 支持（非 TEE 态） |

### 架构结论
1. **标准多租户 AI 沙箱继续以 Firecracker 为主力**：保持最小攻击面与亚 150ms UFFD 内存恢复优势；
2. **VFIO GPU 与 TEE 采用独立 VMM 后端扩展，不破坏 Firecracker 路径**：通过 [hardware.go](../../internal/driver/microvm/hardware.go) 预留的 `PCIDevice`、`ConfidentialConfig` 与 `ConfidentialBackend` 接口，未来在需要 VFIO/TEE 的节点上可插拔接入 Cloud Hypervisor 或 QEMU 后端，共享同一套 `basalt-guest`、vsock RPC 与宿主 `egress` 代理。

---

## 3. 安全与生命周期关键约束

1. **内存快照与 TEE 互斥**：启用 AMD SEV-SNP / Intel TDX 后，Guest 内存由硬件密钥加密，**严禁**执行明文 `PUT /snapshot/create` 内存快照与跨实例内存 `Fork`（fail-closed 返回 409）。
2. **IOMMU 隔离与设备重置**：VFIO GPU 绑定前必须校验 `PCIDevice.Validate()` 与独立 IOMMU Group；沙箱销毁时强制执行 PCI FLR（Function Level Reset）或驱动解绑重置显存，杜绝跨租户显存残留。
3. **远程证明（Attestation）先于密钥下发**：TEE 模式下，`egress.CredentialProvider`（如 `HTTPVaultProvider`）仅在 `ConfidentialBackend.Attest()` 通过外部验证服务（`AttestationURL`）并校验 `InitDataSHA256` 一致后，才允许签发工作负载短时效凭据。
