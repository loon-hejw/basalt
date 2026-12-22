# ADR-0003：外部 LB 节点与 RKE2 集群内部网络（Service VIP / Pod CIDR）的 BGP 原生打通架构

- **日期**：2026-12-22
- **状态**：Accepted
- **关联文档**：
  - [ADR-0001：将 basalt 定位为云原生与 AI 沙箱的共同基础底座](0001-cloud-native-and-ai-sandbox-substrate.md)
  - [ADR-0002：面向下一代 AI 智能体与云原生工作负载的 Phase 5–6 演进决策](0002-phase5-to-phase6-agent-substrate-evolution.md)
  - [ADR-0004：通用虚拟 K8s 网络节点（`basalt-net-bridge`）](0004-universal-virtual-k8s-network-node.md)（跨不可改三层路由器与全主流存量 CNI 场景）
  - [技术设计规范：外部 LB 节点与 RKE2 集群网络打通架构](../specs/2026-12-22-external-lb-cluster-interconnect-design.md)
  - [实施与部署计划：RKE2 Cilium BGP + Basalt 外部 LB 标准化落地](../plans/2026-12-22-external-lb-rke2-deployment-plan.md)

---

## 背景（Context）

在基于 **RKE2 + Basalt** 的标准化部署中，集群内使用 `containerd-shim-basalt-v2`、`basalt-oci` / `basalt-microvm-oci` 双 RuntimeClass 以及 `basalt-k8s-controller`（`agent-sandbox` Addon）承接云原生与 AI 沙箱负载；与此同时，承载南北向入口流量与高可用 VIP 的负载均衡节点（External LB，运行 Keepalived + HAProxy/Envoy/Nginx 或 LVS）**必须部署在 Kubernetes 集群之外**。

由此产生核心网络矛盾：
1. **地址空间隔离**：K8s 内部的 `Pod CIDR`（如 `10.42.0.0/16`）与 `Service CIDR`（如 `10.43.0.0/16`）默认仅在集群节点内部可达，外部 LB 节点的 Linux 路由表无法直接寻址。
2. **传统 NodePort 方案的折中**：仅转发到 NodePort 易带来跨节点二次转发（double-hop）、源 IP 丢失（SNAT），或迫使每个业务手工维护 NodePort 端口表。
3. **外部 LB 宿主机容器安全基线**：外部 LB 节点使用 `basalt run` 承载 Keepalived / BGP 守护进程 / 代理进程，需要避免退化为 `--privileged` 特权容器。

目标环境特征：外部 LB 节点与 RKE2 集群节点处于**同机房或同 VPC 且 L3 可达**，RKE2 可自由选择 **Cilium** 或 **Calico** 作为 CNI，且业务既接受外部 LB 直连 **K8s 内部 Service VIP**，也接受直连 **Pod IP**。

---

## 决策（Decision）

### 1. 数据面主选方案：L3 BGP Native Routing（RKE2 Cilium BGP Control Plane ↔ 外部 LB FRR/BIRD）
- **集群侧**：RKE2 启用 `--cni=cilium`（`routingMode: native` + `kubeProxyReplacement: true` + `bgpControlPlane.enabled: true`），作为主选路线；**Calico BGP**（`BGPConfiguration` + `BGPPeer`）作为等价兼容路线。
- **外部 LB 侧**：在外部 LB 节点上运行 **FRR**（`zebra` + `bgpd` + `bfdd`，或等价 **BIRD**），与 RKE2 节点建立 eBGP Peer，将集群通告的路由直接写入外部 LB 节点的 Linux 内核路由表（FIB），启用 **ECMP 5-tuple 哈希** 与 **BFD 亚秒级故障收敛**。
- **零 Overlay 封装损耗**：在 L3 直通环境下避免 VXLAN/Geneve 额外封装，直接复用 Linux 内核路由转发。

### 2. 同一 BGP 底座上支持两种转发模式（按业务按需混用）
- **模式 A（默认推荐）：Service VIP（`LoadBalancerIP`）直通**
  - Cilium 通过 `CiliumLoadBalancerIPPool` + `CiliumBGPAdvertisement` 向外部 LB 通告内部 Service VIP（如 `10.44.0.0/24`）的 `/32` ECMP 路由。
  - 配合 `externalTrafficPolicy: Local`，**仅本地存在就绪 Pod 的 K8s 节点**才会通告该 Service VIP，外部 LB 直接将流量发往固定 Service VIP，**无需外部 EndpointSlice 同步器**，实现零二次转发与健康节点自动摘除。
  - L7 反向代理（HAProxy / Envoy / Nginx）终结 TCP 后通过 `PROXY Protocol v2` 或 `X-Forwarded-For` 透传客户端真实源 IP，回程路由天然对称；L4 透明转发可按需启用 Cilium DSR。
- **模式 B（进阶按需）：Pod IP 直通**
  - 同一 BGP 会话同时通告各 RKE2 节点的 `PodCIDR`（如 `10.42.x.0/24`），外部 LB 内核原生直达任意 Pod IP。
  - 当业务需要 L7 精细灰度、按 Pod 级主动健康检查或会话粘性时，可在外部 LB 侧叠加 **HAProxy Kubernetes Ingress Controller（External Mode）** 或轻量 `EndpointSlice` 同步器直连 Pod IP。

### 3. 外部 LB 节点统一由 Basalt 以“零 `--privileged`”受限模式托管
复用 `basalt run` 已实现的 `--network host`、单文件 bind mount 与细粒度 `--cap-add` 能力白名单，在外部 LB 宿主机运行基础网络组件：
- **Keepalived**（托管对外 VIP）：`--network host --cap-add NET_ADMIN --cap-add NET_RAW`
- **BIRD2（实测首选）**（接收 BGP 路由并写内核 ECMP FIB）：`--network host --cap-add NET_ADMIN --cap-add NET_RAW --cap-add NET_BIND_SERVICE`（注：实机验证发现 **FRR 10** 的 `privs_init()` 硬编码申请 `CAP_SYS_ADMIN`，不满足零 `CAP_SYS_ADMIN` 基线，因此 Basalt 非特权容器优先选用 **BIRD2**）
- **HAProxy / Envoy**（转发至内部 Service VIP 或 Pod IP）：`--network host --cap-add NET_BIND_SERVICE --cap-add SETUID --cap-add SETGID`

> 若现场存在不可改的中间三层路由器且无法落地纯 L3 BGP，可采用 [ADR-0004](0004-universal-virtual-k8s-network-node.md) 的 **`basalt-net-bridge` 虚拟网络节点**（支持 Flannel/Canal、Calico、Cilium、Kube-OVN、WireGuard）；若合规允许 LB 节点加入集群，亦可将 LB 节点作为带 `edge:NoSchedule` 污点的纯 Worker（Edge Node）加入集群。

所有组件仍处于 `NoNewPrivs=1`、`Seccomp=2`、私有 PID/MNT/IPC/UTS 命名空间、cgroups v2 限额、只读 `/proc` & `/sys` 隔离之下，不授予 `CAP_SYS_ADMIN` / `CAP_SYS_PTRACE` / `CAP_SYS_MODULE`。

### 4. 严格维护 ADR-0001 / ADR-0002 多租户隔离边界
- **不扩大 `basalt` 沙箱权限**：`--network host` 与 `--cap-add` 仅限本地 root 经典服务模式，绝不暴露给 `ModeSession`、`ModeJob`、`basalt-microvm`、`basalt-k8s-controller` 或集群 API。
- **入站最小授权**：通过 `CiliumNetworkPolicy`（或 `NetworkPolicy`）限定外部 LB 节点网段仅允许访问显式打标暴露的网关/业务 Pod，禁止外部 LB 直接触达 `agent-sandbox` / `basalt-microvm` 多租户沙箱 Pod。
- **BGP 路由防劫持**：外部 LB 侧 FRR 必须配置严格 `ip prefix-list`（仅接受集群 `Pod CIDR` 与 `LoadBalancer VIP Pool`，拒绝 `0.0.0.0/0` 及宿主机管理网段）并启用 BGP TCP MD5 认证。

---

## 备选方案对比（Alternatives Considered）

| 备选方案 | 优势 | 放弃/降级为备选的原因 |
| :--- | :--- | :--- |
| **1. `Local` NodePort + PROXY Protocol** | 零 CNI 改造，默认 Canal 即用，内外网段完全解耦 | 外部 LB 无法直接寻址 Service VIP 或 Pod IP，多服务端口管理繁琐；保留为无 BGP 环境下的兜底方案 |
| **2. Cilium / Calico BGP ↔ 外部 LB FRR/BIRD（采纳）** | 零封装损耗、同时覆盖 Service VIP 与 Pod IP 直通、ECMP + BFD 亚秒收敛、原生契合 RKE2 | 需 L3 可达与 BGP 配置；在目标同机房/同 VPC 条件下完全满足 |
| **3. LoxiLB（外部独立 eBPF LB）** | 一体化替代 Keepalived + FRR + L4 LB，原生支持 DSR/UDP/SCTP 与 `kube-loxilb` | 引入独立 eBPF 数据面栈，适合高吞吐 L4/Telco 场景；作为模式 A 的可选一体机替代方案 |
| **4. Calico Non-Cluster Host / WireGuard 子网路由** | 无需 BGP 权限，适合跨子网或 Overlay 集群 | 增加隧道封装开销或额外代理节点；仅在无 BGP 权限时采用 |
| **5. Skupper / 反向隧道（FRP/Rathole）** | 适应严格单向防火墙（DMZ 禁止主动连集群） | L7 反向通道引入额外延迟与连接面运维复杂度；当前环境 L3 可达，无需此折中 |

---

## 影响与约束（Consequences）

### 正面收益
- **架构统一**：外部 LB 与集群内通过标准 BGP 协议解耦，无需将外部 LB 纳管为 K8s Node，也不污染 kubelet/调度域。
- **零二次转发与高可用**：Keepalived VRRP 保障外部入口 VIP 高可用，BGP ECMP + BFD 保障集群节点故障秒级摘除，配合 `externalTrafficPolicy: Local` 消除跨节点转发。
- **安全基线不退化**：外部 LB 节点所有组件均以 Basalt 细粒度能力容器运行，零 `--privileged`；集群内 AI 沙箱与外部入口保持严格网络隔离。

### 运维与工程护栏
- 外部 LB 节点必须开启 `net.ipv4.fib_multipath_hash_policy=1`（L4 五元组 ECMP 哈希）和 `net.ipv4.ip_nonlocal_bind=1`。
- Cilium 必须配置正确的 `ipv4NativeRoutingCIDR`（覆盖 Pod CIDR 及外部 LB 网段）以避免对外部 LB 回包误做 SNAT 或丢弃。
- 生产环境必须配置 BGP `prefix-list` 入站白名单与 MD5 密钥，防止集群侧异常通告覆盖外部 LB 默认路由。
