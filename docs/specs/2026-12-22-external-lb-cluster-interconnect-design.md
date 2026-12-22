# 外部 LB 节点与 RKE2 集群内部网络打通架构设计

- **日期**：2026-12-22
- **关联 ADR**：[ADR-0003](../adr/0003-external-lb-and-cluster-network-interconnect.md)
- **实施计划**：[RKE2 Cilium BGP + Basalt 外部 LB 标准化部署计划](../plans/2026-12-22-external-lb-rke2-deployment-plan.md)

---

## 1. 端到端网络拓扑

外部 LB 节点（`LB-1` / `LB-2`）位于 Kubernetes 集群之外，通过 **Keepalived** 托管对外 VIP，通过 **FRR（BGP + BFD）** 从 RKE2 节点的 **Cilium BGP Control Plane**（或 **Calico BGP**）学习集群内部 **Service VIP Pool** 与 **Pod CIDR** 路由，并由 **HAProxy / Envoy** 将业务流量转发至集群内部。

```mermaid
flowchart LR
    Client["外部客户端"] -->|"目标: 外部 VIP (Keepalived)"| VIP["External VIP\n192.168.10.100"]

    subgraph ExtLB["集群外 LB 节点 (Basalt 零 --privileged 托管)"]
        VIP --> Proxy["HAProxy / Envoy\n(--network host, NET_BIND_SERVICE)"]
        FRR["FRR (bgpd + zebra + bfdd)\n(--network host, NET_ADMIN/NET_RAW)"] -->|"写入 ECMP 路由"| FIB["Linux Kernel FIB\n10.44.0.10/32 -> ECMP(Node1, Node2)\n10.42.1.0/24 -> Node1\n10.42.2.0/24 -> Node2"]
        Proxy -->|"模式 A: Service VIP\n模式 B: Pod IP"| FIB
    end

    subgraph RKE2["RKE2 集群 (Cilium Native Routing + BGP + Basalt RuntimeClass)"]
        N1["RKE2 Node 1\nCilium eBPF + BGP Agent"]
        N2["RKE2 Node 2\nCilium eBPF + BGP Agent"]
        P1["业务 Pod / Ingress\n10.42.1.15 (basalt-container)"]
        P2["业务 Pod / Ingress\n10.42.2.28 (basalt-container)"]
        SB["AI 沙箱 Pod\n(basalt-microvm)\nNetworkPolicy 默认拒绝外部 LB"]
        N1 --- P1
        N2 --- P2
        N2 -.- SB
    end

    FIB -->|"L3 原生路由 (无 VXLAN 封装)"| N1
    FIB -->|"L3 原生路由 (无 VXLAN 封装)"| N2
    N1 -.->|"eBGP + BFD (AS 65001 <-> AS 65000)"| FRR
    N2 -.->|"eBGP + BFD (AS 65001 <-> AS 65000)"| FRR
```

### 两种转发模式的数据面时序对比

```mermaid
sequenceDiagram
    participant C as External Client
    participant LB as External LB (HAProxy/Envoy + FRR)
    participant N as RKE2 Node (Cilium eBPF)
    participant P as Target Pod (10.42.1.15)

    Note over C,P: 模式 A：Service VIP 直通（默认推荐，无需外部 EndpointSlice 同步器）
    C->>LB: TCP/HTTP -> External VIP:443
    LB->>LB: 查内核 FIB: 10.44.0.10/32 -> ECMP(Node1, Node2)
    LB->>N: TCP (PROXY Protocol v2 / XFF) -> 10.44.0.10:80
    N->>P: Cilium eBPF 本地 DNAT (externalTrafficPolicy: Local, 0 二次转发)
    P-->>N: Response -> Src=LB Node IP
    N-->>LB: 对称回包 -> External LB Node IP
    LB-->>C: Response

    Note over C,P: 模式 B：Pod IP 直通（按需用于 L7 精细灰度/按 Pod 探活）
    C->>LB: HTTP -> External VIP:443
    LB->>LB: 查内核 FIB: 10.42.1.0/24 -> via Node1
    LB->>N: HTTP -> 10.42.1.15:8080
    N->>P: L3 直投本地 Pod (无 DNAT)
    P-->>LB: 直连对称回包 -> External LB Node IP
    LB-->>C: Response
```

---

## 2. RKE2 + Cilium Native Routing 与 BGP 控制面设计

### 2.1 RKE2 基础配置要点
- 禁用 `kube-proxy`，将 Service 负载均衡完全交给 Cilium eBPF（`kubeProxyReplacement: true`），消除 iptables 性能瓶颈并原生支持 `externalTrafficPolicy: Local` 与可选 DSR。
- 采用 `routingMode: native` + `autoDirectNodeRoutes: true`（同二层）或配合机房 L3 路由，确保 Pod CIDR 流量直接走原生 IP 路由而非 VXLAN 封装。
- `ipv4NativeRoutingCIDR` 必须覆盖集群 `Pod CIDR`（若外部 LB 网段与 Pod CIDR 在同一超网或需要直通免伪装，按需配置 `ipMasqAgent` / `nonMasqueradeCIDRs` 将外部 LB 网段纳入免 SNAT 列表，避免集群回包被误做 Masquerade）。

### 2.2 BGP 路由通告策略（Cilium BGP v2 CRDs）
同一套 BGP 会话同时支持模式 A 与模式 B：
1. **`CiliumLoadBalancerIPPool`**：为需要向外部 LB 暴露的内部 Service 分配专用 VIP 池（例如 `10.44.0.0/24`，与 Node CIDR、Pod CIDR、Service ClusterIP CIDR 严格不重叠）。
2. **`CiliumBGPAdvertisement`**：
   - 通告 `Service` 类型（`addresses: [LoadBalancerIP]`），按标签筛选 `expose.basalt.io/external-lb: "true"` 的 Service。
   - 通告 `PodCIDR` 类型，使外部 LB 自动拥有各节点 Pod 子网路由（支撑模式 B 与运维诊断直通）。
3. **`CiliumBGPPeerConfig`**：
   - 配置 `timers.connectRetryTimeSeconds: 5`（Cilium 默认 `120s`，显式调小可保障外部 LB 重启后秒级恢复建连）、`timers.holdTimeSeconds: 9`、`timers.keepAliveTimeSeconds: 3`，并在支持环境下开启 **BFD**（`300ms` 探测 × 3 倍超时 = `900ms` 快速收敛）。
   - 若外部 LB 与 RKE2 节点跨三层网关（非直连同二层），设置 `ebgpMultihop: 4`。
   - 通过 `authSecretRef` 启用 BGP TCP MD5 认证。
4. **`CiliumBGPClusterConfig`**：将节点选择器匹配到所有 Worker / Edge 节点（或仅匹配专用 Edge 节点以收窄 BGP Peer 规模）。

### 2.3 等价备选：Calico BGP 配置要点
若集群采用 RKE2 `--cni=calico`：
- 关闭 IPIP/VXLAN 全封装（`ipipMode: Never` 或 `CrossSubnet`，`vxlanMode: Never`）。
- 在 `BGPConfiguration` 中同时声明 `serviceLoadBalancerIPs`（模式 A）和/或 `serviceClusterIPs`（直接暴露 ClusterIP 段）以及 `asNumber: 65001`。
- 通过 `BGPPeer` 指向外部 LB 节点的 FRR/BIRD（`asNumber: 65000`），同样获得 ECMP 路由与 Pod CIDR 直通能力。

---

## 3. 外部 LB 节点的 Basalt 零 `--privileged` 托管模型

Basalt 的 `basalt run` 已原生支持 `--network host`、细粒度 `--cap-add`（白名单：`NET_ADMIN`、`NET_RAW`、`NET_BIND_SERVICE`、`SETUID`、`SETGID`、`KILL`）以及单文件 bind mount（保持 `O_NOFOLLOW` + `nodev,nosuid`）。外部 LB 节点上的全部核心组件均可零 `--privileged` 运行：

| 组件 | 职责 | `basalt run` 关键参数 | 生效能力位图（`CapEff/Bnd/Amb`） | Seccomp 额外放行 Socket Family |
| :--- | :--- | :--- | :--- | :--- |
| **Keepalived** | VRRP 托管对外 VIP，主备秒级切换 | `--network host --cap-add NET_ADMIN --cap-add NET_RAW` | `0x00003000`（仅 `NET_ADMIN`+`NET_RAW`） | `AF_NETLINK` + `AF_PACKET` |
| **BIRD2（实测首选）** | 与 RKE2 Cilium/Calico 建 BGP+BFD，写内核 ECMP FIB | `--network host --cap-add NET_ADMIN --cap-add NET_RAW --cap-add NET_BIND_SERVICE` | 仅白名单 3 项（零 `SYS_ADMIN`；注：FRR 10 硬编码申请 `CAP_SYS_ADMIN`，非特权容器推荐 BIRD2） | `AF_NETLINK` + `AF_PACKET` |
| **HAProxy / Envoy** | L4/L7 代理，转发至内部 Service VIP 或 Pod IP | `--network host --cap-add NET_BIND_SERVICE --cap-add SETUID --cap-add SETGID` | 仅白名单 3 项 | 仅默认 `AF_UNIX`/`AF_INET`/`AF_INET6` |

> [!NOTE]
> 所有上述容器均自动继承 `NoNewPrivs=1`、`Seccomp=2`、私有 PID/MNT/IPC/UTS 命名空间、cgroups v2（`--memory` / `--cpu` / `pids.max`）、只读 `/proc`（含 `MaskProc`）与只读 `/sys`，既满足基础设施网络操作需求，又避免 `--privileged` 带来的宿主机逃逸风险。

### 外部 LB 宿主机必需 Sysctl 参数
- `net.ipv4.ip_nonlocal_bind = 1`：允许 HAProxy/Envoy 在 Keepalived 处于 BACKUP 状态时提前绑定对外 VIP。
- `net.ipv4.fib_multipath_hash_policy = 1`：将 Linux 内核 ECMP 哈希从 L3（仅源/目的 IP）升级为 **L4 五元组**（源/目的 IP + 端口 + 协议），避免同一外部 LB 发往同一 Service VIP 的所有连接全部哈希到同一个 K8s 节点。
- `net.ipv4.ip_forward = 1`：若外部 LB 同时承担 L3 转发或 L4/DSR 角色时必须开启。
- `net.ipv4.conf.all.rp_filter = 2`（松散反向路径校验）：仅在启用 L4 DSR（非对称回程）时必须设为 `2`；纯 L7 反向代理可保持严格模式 `1`。

---

## 4. 回程路由对称性、源 IP 保留与故障收敛

### 4.1 避坑：非对称路由（Asymmetric Routing）
若外部 LB 以透明代理方式直接保留客户端公网源 IP 发包给 K8s Pod，而 K8s Pod 的默认网关指向机房路由器而非外部 LB，则回包会绕过外部 LB 直接返回客户端，导致客户端收到陌生源 IP 的回包或外部 LB 连接表半开失败。

生产推荐两种清晰解法（二选一，切勿混配）：
1. **L7 反向代理（HAProxy / Envoy / Nginx，默认推荐）**：
   - 外部 LB 终结客户端 TCP，以 **外部 LB 节点自身 IP** 作为源地址连接集群内 Service VIP 或 Pod IP，回包天然沿原路返回外部 LB（100% 路由对称）。
   - 通过 **PROXY Protocol v2**（L4 TCP 场景）或 **`X-Forwarded-For` / `Forwarded`**（HTTP/HTTPS 场景）向集群内 Ingress/业务透传真实客户端 IP。
2. **L4 高性能 DSR（Direct Server Return，高吞吐场景）**：
   - 若需要外部 LB 不经过回程流量（如视频流/大文件下载），可采用 **Cilium DSR**（Geneve/IP Option）或 **LoxiLB（`loxilb` + `kube-loxilb`）** 替代手工拼装的 L4 转发层，并配合 `rp_filter=2`。

### 4.2 故障收敛时间预算

| 故障域 | 检测机制 | 预期收敛时间 | 行为 |
| :--- | :--- | :--- | :--- |
| 外部 LB 活跃节点宕机 | Keepalived VRRP（`advert_int 1`） | `~3s` | 备 LB 接管对外 VIP 并发送 Gratuitous ARP |
| RKE2 Worker 节点宕机/断网 | FRR ↔ Cilium BFD（`300ms × 3`） | `< 1s` | 外部 LB 内核 FIB 立即摘除失效节点 ECMP 下一跳 |
| 节点上最后一个目标 Pod 退出 | `externalTrafficPolicy: Local` + BGP Withdraw | `< 1s` | Cilium 自动撤销该节点对 Service VIP 的 BGP 通告 |
| 单个 Pod 探活失败（模式 B） | HAProxy / Envoy 主动健康检查 | `1–2s` | 摘除异常 Pod IP 端点 |

---

## 5. 安全边界与路由防护

1. **FRR 入站前缀过滤（强制）**：外部 LB 的 FRR 必须配置 `ip prefix-list CLUSTER-IN`，**仅允许**集群 `Pod CIDR`（如 `10.42.0.0/16 le 24`）与内部 `LoadBalancer VIP Pool`（如 `10.44.0.0/24 le 32`），显式 `deny any`，杜绝集群侧误配或恶意通告劫持外部 LB 的 `0.0.0.0/0` 默认路由或管理网段。
2. **BGP 会话认证**：启用 TCP MD5 密码（`neighbor ... password` + Cilium `authSecretRef`）。
3. **集群内多租户隔离（保护 `basalt-microvm` / `agent-sandbox`）**：
   - 为 AI 沙箱命名空间（`basalt-k8s-controller` 托管）配置默认拒绝入站的 `CiliumNetworkPolicy`，明确拒绝来自外部 LB 网段（`fromCIDR: <ext-lb-cidr>`）的任何直连流量。
   - 仅带有 `expose.basalt.io/external-lb: "true"` 标签的业务 Service / Ingress Pod 允许接收来自外部 LB 网段的流量。

---

## 6. 可选一体机替代方案：LoxiLB

若团队不希望在外部 LB 节点分别维护 Keepalived + FRR + HAProxy 三个组件，且业务以**超高吞吐 L4（TCP/UDP/SCTP）或原生 DSR** 为主，可直接采用开源 **LoxiLB**（`loxilb` 运行于集群外独立节点 + `kube-loxilb` 控制器运行于 RKE2 集群内）：
- `kube-loxilb` 监听 K8s `Service`/`EndpointSlice`，通过 API 同步给外部 `loxilb`；
- 外部 `loxilb` 内置 eBPF/XDP 转发、BGP 与 VRRP 高可用，可直接以 DSR 或 FullNAT 模式将流量直投集群节点/Pod。
- 与本文主选的 **Cilium BGP + FRR + HAProxy** 相比，LoxiLB 更偏重 L4 硬件级替代，而 HAProxy/Envoy 组合在 L7 HTTP/gRPC/TLS 治理、可观测性与运维通用性上更具优势，二者可按场景选用。
