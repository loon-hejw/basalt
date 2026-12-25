# basalt 架构与设计文档索引

本目录收录 `basalt` 的架构决策、技术设计和里程碑实施计划。

## 架构决策记录（ADR）

- [ADR-0001：将 basalt 定位为云原生与 AI 沙箱的共同基础底座](adr/0001-cloud-native-and-ai-sandbox-substrate.md)（2026-12-02，Accepted）
- [ADR-0002：面向下一代 AI 智能体与云原生工作负载的 Phase 5–6 演进决策](adr/0002-phase5-to-phase6-agent-substrate-evolution.md)（2026-12-04，Accepted）
- [ADR-0003：外部 LB 节点与 RKE2 集群内部网络（Service VIP / Pod CIDR）的 BGP 原生打通架构](adr/0003-external-lb-and-cluster-network-interconnect.md)（2026-12-22，Accepted）
- [ADR-0004：通用虚拟 K8s 网络节点（`basalt-net-bridge`）——零 Kubelet 适配全主流 CNI 的外部 LB 集群直通底座](adr/0004-universal-virtual-k8s-network-node.md)（2026-12-22，Proposed）

## 设计规范与技术评估（Specs）

- [`basalt-net-bridge` 通用虚拟 K8s 网络节点架构设计](specs/2026-12-22-basalt-net-bridge-design.md)（2026-12-22）
- [外部 LB 节点与 RKE2 集群内部网络打通架构设计](specs/2026-12-22-external-lb-cluster-interconnect-design.md)（2026-12-22）
- [Phase 5–6 演进架构与技术设计](specs/2026-12-04-phase5-to-phase6-evolution-design.md)（2026-12-04）
- [MicroVM VFIO GPU 直通与机密计算（CoCo / TEE）技术评估](specs/2026-12-04-vfio-gpu-and-confidential-microvm-evaluation.md)（2026-12-04）
- [Phase 2–4 长期架构路线图与技术设计](specs/2026-12-02-phase2-to-phase4-roadmap-design.md)（2026-12-02）
- [macOS 上的 Linux OCI 沙箱评估（Go vz vs Apple container）](specs/2026-12-01-macos-microvm-evaluation.md)（2026-12-01）
- [统一容器与沙箱架构设计（Phase 1）](specs/2026-11-30-unified-container-sandbox-design.md)（2026-11-30）
- 历史核心运行时设计：
  - [basalt 初始架构设计（M1–M7）](specs/2026-06-10-basalt-design.md)
  - [M8：OCI Registry 拉取与内容寻址层设计](specs/2026-06-11-m8-registry-design.md)
  - [M10：流水线 Context 源码挂载、纯 Entrypoint 运行与共享层 GC](specs/2026-06-11-m10-design.md)
  - [M12：`--privileged` 嵌套 basalt 设计](specs/2026-06-11-m12-privileged-nested-design.md)

## 当前实施计划

- [Phase 2 实施与验收](plans/2026-12-02-phase2-implementation.md)（2026-12-02，已完成并联合验收）涵盖 Linux 容器与 Firecracker 的交互进程、OCI 多层挂载、认证预览及客户端契约。
- [Phase 3 实施计划](plans/2026-12-03-phase3-implementation.md)（2026-12-03，本地代码与单测已落地，待 Linux KVM / K8s 实机验收）涵盖 Firecracker 内存快照与 UFFD 评估、OCI Runtime 与 `containerd-shim-basalt-v2`、Rootless 常驻服务及 Lazy Pull 评估。
- [Phase 4 实施计划](plans/2026-12-03-phase4-implementation.md)（2026-12-03，本地代码、边界门禁与单测已落地，待 Linux KVM / K8s / 签名 macOS 实机验收）涵盖 Apple Silicon `Go vz` 正式驱动、K8s `agent-sandbox` 控制器与控制面热备、租户计量 / OTel / CDI GPU 及生态互操作。
- [Phase 5 实施计划](plans/2026-12-04-phase5-implementation.md)（2026-12-04，本地代码、边界门禁与单测已落地，待 Linux KVM / K8s 实机验收）涵盖 UFFD `< 150 ms` 与 `Checkpoint / Rewind / Memory Fork`、Local-First 同构体验（`Sandboxfile` + 本地 SDK + MCP Tool Bundle）以及 `basalt-microvm-oci` Pod VM。
- [Phase 6 实施计划](plans/2026-12-04-phase6-implementation.md)（2026-12-04，本地代码、模板套件与单测已落地，待 Linux GPU / KVM 实机验收）涵盖多模态沙箱套件（Code Interpreter / Browser-Use / Desktop）、MicroVM 内 Safe DinD 与只读 OCI Image Volumes、L7 细粒度出口治理及实机 CDI GPU / TEE 预研。
- [RKE2 Cilium BGP + Basalt 外部 LB 标准化部署实施计划](plans/2026-12-22-external-lb-rke2-deployment-plan.md)（2026-12-22，已在 `10.216.189.152` 完成 5 项全链路实机门禁验收）涵盖外部 LB 节点零 `--privileged` 运行 Keepalived + BIRD2 + HAProxy，以及与 RKE2 Cilium/Calico BGP 打通内部 Service VIP 与 Pod CIDR 的全流程与故障演练门禁。
- [`basalt-net-bridge` 通用虚拟 K8s 网络节点实施计划](plans/2026-12-22-basalt-net-bridge-implementation.md)（2026-12-22，独立子模块 `cmd/basalt-net-bridge` 含 CNI/Overlay/Peers、Service/Ingress 平面与单元测试已落地并通过 Linux 编译与测试）涵盖 Flannel/Canal、Calico、Cilium、Kube-OVN 与 WireGuard 全主流 CNI 驱动及本地 IPVS / Proxy Sync / `SafetyGuard`（`RTPROT_BASALT=188`）。
- **Basalt 产品套件化重构（2026-12-25，已完成全量测试与边界门禁验证）**：将仓库收口为基于共享虚拟化/容器化底座的单仓多产品套件——**Basalt Sandbox**（`basalt-sandbox`，含一键本地 `up` + 内置 Web 控制台 + 集群 `server`/`worker`/`router` + 修复闭环的 Python/TS SDK）、**Basalt CI**（`basalt-ci`，含 `init`/`run`/`container`/`registry`/`doctor`）、**Basalt SLB**（`basalt-slb`，含 `init`/`check`/`doctor`/`serve`/`status`），冻结 **K8s Runtime**，并将未接线的 GUI/Mobile 原型隔离至 `experimental/`。

## 历史实现计划（Plans）

- [M1：骨架与命名空间](plans/2026-06-10-m1-skeleton-namespace.md)
- [M2：Rootfs 与 OverlayFS](plans/2026-06-10-m2-rootfs.md)
- [M3：Cgroup v2 资源限制](plans/2026-06-10-m3-cgroups.md)
- [M4：容器生命周期管理](plans/2026-06-10-m4-lifecycle.md)
- [M5：桥接网络与 NAT](plans/2026-06-10-m5-network.md)
- [M6：数据卷挂载](plans/2026-06-10-m6-volumes.md)
- [M7：CI 流水线执行器](plans/2026-06-10-m7-pipeline.md)
- [M8：Registry 客户端](plans/2026-06-11-m8-registry.md)
- [M10：Context、Entrypoint 与 GC](plans/2026-06-11-m10-context-entrypoint-gc.md)
- [M12：`--privileged` 嵌套运行](plans/2026-06-11-m12-privileged-nested.md)
