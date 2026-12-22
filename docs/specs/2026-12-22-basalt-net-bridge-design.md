# `basalt-net-bridge` 通用虚拟 K8s 网络节点架构设计规范

- **日期**：2026-12-22
- **关联 ADR**：[ADR-0004](../adr/0004-universal-virtual-k8s-network-node.md)、[ADR-0003](../adr/0003-external-lb-and-cluster-network-interconnect.md)
- **实施计划**：[分阶段研发与多 CNI 验证路线图](../plans/2026-12-22-basalt-net-bridge-implementation.md)

---

## 1. 系统总体架构与跨三层路由器发包路径

`basalt-net-bridge` 运行在集群外的 Linux LB 节点上（由 `basalt run --network host --cap-add NET_ADMIN --cap-add NET_RAW` 零 `--privileged` 托管），不安装 `kubelet`，通过只读 Watch + 最小化虚拟节点元数据注册，将外部 LB 节点无缝接入存量 K8s 集群的数据平面。

```mermaid
flowchart TB
    subgraph ExtLB["外部 LB 节点 (LB-1: 10.216.8.11, 无 kubelet)"]
        VIP["对外 VIP 10.216.8.88\n(Keepalived + vrrp_script)"]
        Proxy["Nginx / HAProxy / Envoy\n(唯一 L7 代理层)"]
        subgraph Bridge["basalt-net-bridge (Basalt 容器: NET_ADMIN + NET_RAW)"]
            Guard["SafetyGuard\nRTPROT_BASALT=188\n前缀/命名空间白名单"]
            VNode["VirtualNodeRegistrar\n虚拟节点注解与心跳"]
            Driver["CNIDriver 插件\nflannel / calico / bgp-bird /\ncilium / kubeovn / wireguard"]
            SvcPlane["ServicePlane\nIPVS (kube-ipvs0) /\nProxy Sync / DNS Forward"]
            Health["/healthz & /metrics\n(联动 Keepalived 降权)"]
        end
        Kernel["Linux 内核网络栈\nkube-ipvs0 (ClusterIP) + flannel.1/vxlan/tunl0/wg0\nFIB: 10.42.x.0/24 dev flannel.1 src 10.42.254.1 proto 188"]
    end

    Router["企业三层路由器 / 防火墙\n(不可改配置! 仅放行物理 IP 间隧道端口)"]

    subgraph K8s["存量 K8s 集群 (不改 CNI / 不装 MetalLB / 无多余 Ingress)"]
        API["K8s API Server (6443)"]
        N1["真实 K8s 节点 10.216.20.21\nCNI 自动学到回程 10.42.254.0/25"]
        P1["业务 Pod 10.42.1.15"]
        SB["AI 沙箱 Pod (basalt-microvm)\nNetworkPolicy 拒绝 10.42.254.0/24"]
        N1 --- P1
        N1 -.- SB
    end

    VIP --> Proxy
    Proxy -->|"直连 ClusterIP 或 Pod IP"| Kernel
    VNode -.->|"注册虚拟 Node 注解"| API
    Driver -.->|"Watch Nodes/CRDs"| API
    SvcPlane -.->|"Watch Service/EndpointSlice"| API
    Driver --> Guard --> Kernel
    SvcPlane --> Guard
    Health -.->|"健康探活"| VIP
    Kernel -->|"外层物理 IP 封装 (UDP 8472/4789/51820)"| Router
    Router -->|"普通 L3 转发"| N1
```

### 跨不可改三层路由器的端到端报文时序（以存量 Flannel/Canal VXLAN + 本地 IPVS 为例）

```mermaid
sequenceDiagram
    participant C as 外部客户端
    participant LB as 外部 LB HAProxy (10.216.8.11)
    participant FIB as 外部 LB 内核 (kube-ipvs0 + flannel.1)
    participant R as 企业三层路由器 (不认识 10.42/10.43)
    participant N as K8s Worker (10.216.20.21)
    participant P as 业务 Pod (10.42.1.15)

    C->>LB: HTTPS -> 10.216.8.88:443
    LB->>FIB: connect(10.43.10.20:80) [ClusterIP]
    Note over FIB: IPVS DNAT: 10.43.10.20:80 -> 10.42.1.15:8080<br/>查路由: 10.42.1.0/24 dev flannel.1 src 10.42.254.1<br/>自动选用虚拟节点源 IP 10.42.254.1 (零 SNAT!)
    FIB->>R: VXLAN UDP 8472: Outer 10.216.8.11 -> 10.216.20.21<br/>Inner 10.42.254.1 -> 10.42.1.15:8080
    R->>N: 普通 L3 路由直达 10.216.20.21:8472
    Note over N: flannel.1 解封装 (VNI=1) -> 本地直投 Pod
    N->>P: Inner 10.42.254.1 -> 10.42.1.15:8080
    P-->>N: Reply: 10.42.1.15 -> 10.42.254.1
    Note over N: 真实节点 flanneld 已自动学到<br/>10.42.254.0/25 -> VXLAN 10.216.8.11
    N-->>R: VXLAN UDP 8472: Outer 10.216.20.21 -> 10.216.8.11
    R-->>FIB: 普通 L3 路由返回 10.216.8.11
    FIB-->>LB: IPVS 逆向还原 10.43.10.20:80 -> 10.42.254.1
    LB-->>C: HTTPS Response
```

---

## 2. 仓库目录与依赖边界（ADR-0001 守卫）

`cmd/basalt-net-bridge` 作为独立 Go 子模块，绝不向根模块 `go.mod` 引入 `k8s.io/client-go` 或 `vishvananda/netlink` 新依赖（仅子模块自身依赖）：

```text
cmd/basalt-net-bridge/
├── go.mod                      # module github.com/hejw/basalt/cmd/basalt-net-bridge
├── go.sum
├── main.go                     # CLI 入口、信号处理、Graceful Shutdown
└── internal/
    ├── config/                 # YAML 配置解析与严格校验
    ├── guard/                  # SafetyGuard: 前缀白名单、RTPROT_BASALT=188 路由所有权与 GC
    ├── vnode/                  # VirtualNodeRegistrar: 不可调度虚拟 Node 注册、续约与清理
    ├── cni/
    │   ├── driver.go           # CNIDriver 接口 & Auto-Detector
    │   ├── flannel_linux.go    # flannel-vxlan & flannel-hostgw (netlink: flannel.1/FDB/ARP/Route)
    │   ├── calico_linux.go     # calico-vxlan & calico-ipip (netlink: vxlan.calico/tunl0 + CRD)
    │   ├── bgp_bird.go         # bgp-bird (Cilium/Calico/MetalLB BGP -> BIRD2 渲染与重载)
    │   ├── cilium_ext.go       # cilium-external (CiliumExternalWorkload / BGP 适配)
    │   ├── kubeovn.go          # kubeovn-gateway (Underlay Subnet / VpcNatGateway 适配)
    │   └── wireguard_linux.go  # wireguard (通用兜底 NETLINK_GENERIC wg0 驱动)
    ├── serviceplane/
    │   ├── ipvs_linux.go       # 本地 kube-ipvs0 + IPVS Netlink 编程 (ClusterIP -> Pod IPs)
    │   ├── proxy_sync.go       # HAProxy Runtime API / Nginx upstream 热同步
    │   └── dns_forward.go      # 可选 *.svc.cluster.local CoreDNS 转发器
    └── health/                 # /healthz (Keepalived vrrp_script 探针) & /metrics
```

同步在 [tests/depguard_test.go](file:///Users/hejw/project/likedocker/tests/depguard_test.go) 的 `submodules` 列表中新增 `net-bridge` 条目：确保 `CGO_ENABLED=0`（`linux/amd64` 与 `linux/arm64`）、且禁止引入 `github.com/containerd/containerd`、`github.com/Code-Hex/vz`、`github.com/modelcontextprotocol/go-sdk` 等无关依赖。

---

## 3. 声明式配置规范（`basalt-net-bridge.yaml`）

```yaml
apiVersion: netbridge.basalt.io/v1alpha1
kind: BridgeConfig

cluster:
  kubeconfig: /etc/basalt-net-bridge/kubeconfig
  resyncPeriod: 30s

virtualNode:
  name: basalt-vnode-lb-1           # 必须与 RBAC resourceNames 一致
  publicIP: 10.216.8.11             # 外部 LB 宿主机物理 IP（隧道外层源 IP）
  returnCIDR: 10.42.254.0/25        # LB-1 专属回程子网（LB-2 用 10.42.254.128/25，互不重叠）
  returnIP: 10.42.254.1             # 绑定到本机隧道网卡并作为所有注入路由的 src 提示
  registerNode: true                # Flannel/Calico VXLAN 需 true；纯 BGP 模式为 false

cni:
  driver: auto                      # auto | flannel-vxlan | flannel-hostgw | calico-vxlan | calico-ipip | bgp-bird | cilium-external | kubeovn-gateway | wireguard
  vxlan:
    interface: flannel.1
    vni: 1
    port: 8472
    mtu: 1450                       # 自动扣除 50B VXLAN 封装开销
  bgp:
    localASN: 65000
    clusterASN: 65001
    birdConfigPath: /etc/bird.conf
    birdReloadCmd: "birdc configure"

scope:
  # 强制白名单：SafetyGuard 拒绝超出此范围的任何路由（硬性禁止 0.0.0.0/0）
  allowedPodCIDRs:
    - 10.42.0.0/16
  allowedServiceCIDRs:
    - 10.43.0.0/16
    - 10.44.0.0/24
  # 仅导入指定命名空间/标签的 Service（保护 agent-sandboxes 等敏感租户）
  allowedNamespaces:
    - prod
    - ingress-system
  serviceSelector: "expose.basalt.io/external-lb=true"

servicePlane:
  ipvs:
    enabled: true
    dummyInterface: kube-ipvs0
    scheduler: rr                   # rr | wrr | lc | sh
    gracefulDrainWeight: 0
  proxySync:
    enabled: false
    backend: haproxy                # haproxy | nginx
    haproxySocket: /run/haproxy/admin.sock
  dnsForward:
    enabled: false
    listenAddr: 127.0.0.54:53
    clusterDomain: cluster.local
    coreDNSClusterIP: 10.43.0.10

health:
  listenAddr: 127.0.0.1:19090       # /healthz 与 /metrics，供 Keepalived vrrp_script 探活
```

---

## 4. 核心接口与多 CNI 驱动协议细节

### 4.1 核心 Go 接口

```go
// NodePeer 描述从 K8s API / CNI CRD 提取的单个集群节点网络元数据。
type NodePeer struct {
    Name        string
    PublicIP    netip.Addr
    PodCIDRs    []netip.Prefix
    VtepMAC     net.HardwareAddr   // Flannel / Calico VXLAN
    TunnelIP    netip.Addr         // Calico VXLAN / IPIP tunnel IP
    WireGuardPK string             // WireGuard public key
    Annotations map[string]string
}

type CNIDriver interface {
    Name() string
    Init(ctx context.Context, g *guard.SafetyGuard) (LocalEndpoint, error)
    ReconcilePeer(ctx context.Context, peer NodePeer) error
    RemovePeer(ctx context.Context, nodeName string) error
    Healthy() error
    Cleanup() error
}

type ServiceEndpoint struct {
    Namespace   string
    Name        string
    ClusterIP   netip.Addr
    Ports       []ServicePort
    Backends    []EndpointBackend  // Ready Pod IP + TargetPort + NodeName
}

type ServicePlane interface {
    Sync(ctx context.Context, svcs []ServiceEndpoint) error
    Cleanup() error
}
```

### 4.2 六大 CNI 驱动实现规范

| 驱动名 | 适用插件与模式 | 自动探测依据 | 本地 Netlink/控制面操作 | 关键协议注意事项 |
| :--- | :--- | :--- | :--- | :--- |
| **`flannel-vxlan`** | Flannel / RKE2 Canal VXLAN | `Node` 注解 `flannel.alpha.coreos.com/backend-type == "vxlan"` | 创建 `flannel.1`（`VxlanId=1`, `Port=8472`, `Learning=false`, `MTU=1450`），绑定 `returnIP/32`；对每个节点写：① `Neigh`（永久 ARP：`TunnelIP → VtepMAC`）、② `Bridge FDB`（`VtepMAC → PublicIP`）、③ `Route`（`<PodCIDR> via <TunnelIP> dev flannel.1 onlink src <returnIP> proto 188`） | 虚拟 `Node` 写入 `flannel.alpha.coreos.com/{public-ip, backend-type, backend-data}` 后，集群真实节点 `flanneld` 自动双向建立 FDB |
| **`flannel-hostgw`** | Flannel Host-GW | `backend-type == "host-gw"` | 直接写三层路由 `<PodCIDR> via <PublicIP> src <returnIP> proto 188` | 需外部 LB 与集群节点同二层可达 |
| **`calico-vxlan` / `calico-ipip`** | Calico VXLAN / IPIP | `Node` 注解含 `projectcalico.org/IPv4VXLANTunnelAddr` 或 `IPv4IPIPTunnelAddr` | **VXLAN**：建 `vxlan.calico`（`VxlanId=4096`, `Port=4789`, `MTU=1450`）+ ARP/FDB/Route；**IPIP**：启用 `tunl0`（`MTU=1480`）+ `Route(<PodCIDR> via <PublicIP> dev tunl0 onlink src <returnIP> proto 188)` | 同步 Watch Calico `IPAMBlock`/`BlockAffinity` CRD；回程注册虚拟 Calico `Node`/`BlockAffinity` 或对接官方 Non-Cluster Host |
| **`bgp-bird`** | Cilium Native/Tunnel BGP、Calico BGP、MetalLB BGP | 配置显式指定或探测到 `CiliumBGPClusterConfig` / `BGPPeer` | 动态渲染 `/etc/bird.conf`（`merge paths on` + `cluster_in` 严格前缀白名单）并调用 `birdc configure` 热重载 | **零 `CAP_SYS_ADMIN`**（实测优于 FRR 10）；Cilium 侧配置 `connectRetryTimeSeconds: 5` |
| **`cilium-external`** | Cilium VXLAN/Geneve 需完整 eBPF Identity | 存在 `cilium.io/v2 CiliumExternalWorkload` CRD | 拒绝伪造裸 VXLAN（Cilium VNI 承载 24-bit Security Identity，裸帧会被 `bpf_overlay.c` 丢弃）；引导通过 `CiliumExternalWorkload` CRD 或切换 `bgp-bird` 模式接入 | 保证 Cilium eBPF 策略引擎完整生效 |
| **`kubeovn-gateway`** | Kube-OVN Underlay / Geneve | 存在 `kubeovn.io/v1 Subnet` CRD | OVN Geneve 含逻辑端口 TLV，不伪造原始 Geneve 帧；Underlay 模式直接写子网路由，Overlay 模式对接 Kube-OVN `VpcNatGateway` / BGP External Gateway | 避免破坏 OVN 逻辑流表 |
| **`wireguard`** | 任意未知/私有 CNI 或强防火墙 | 显式启用 `--driver wireguard` | 通过 `NETLINK_GENERIC` 管理本机 `wg0`（`MTU=1420`），对接集群内 2 副本轻量 WireGuard 网关 Pod，将允许的 `PodCIDR`/`ServiceCIDR` 通过 ECMP 路由指向 2 个网关对端 | 100% 屏蔽底层 CNI 差异与中间路由器限制 |

---

## 5. 内核网络关键细节与生产避坑设计

### 5.1 用路由 `src` 提示彻底消除 SNAT Hack
对每条由 `basalt-net-bridge` 写入内核的隧道路由（`flannel.1` / `vxlan.calico` / `tunl0` / `wg0`），一律设置 `RTA_PREFSRC = <returnIP>`（例如 `10.42.254.1`）：
- 外部 LB 上任何未绑定源 IP 的客户端（HAProxy、Nginx、`curl`）访问 Pod IP 或 IPVS ClusterIP 时，Linux 内核路由查找会自动选定 `10.42.254.1` 作为源 IP；
- 目标 Pod 回包发往 `10.42.254.1`，经由集群内真实节点的隧道表 **100% 对称原路返回外部 LB**，不需要写任何脆弱的 `iptables MASQUERADE` 规则，且严格 `rp_filter=1` 下也不会丢包。

### 5.2 双外部 LB 高可用防冲突设计
- `LB-1`（`10.216.8.11`）注册 `basalt-vnode-lb-1`，分配回程子网 `10.42.254.0/25`，`returnIP = 10.42.254.1`；
- `LB-2`（`10.216.8.12`）注册 `basalt-vnode-lb-2`，分配回程子网 `10.42.254.128/25`，`returnIP = 10.42.254.129`；
- 两台 LB 拥有完全独立的 VTEP MAC、独立回程子网与独立连接追踪表，Keepalived 对外 VIP（`10.216.8.88`）主备切换时**零 VTEP 冲突、零路由震荡**。

### 5.3 避免虚拟 `Node` 被系统 DaemonSet 污染
在 `VirtualNodeRegistrar` 创建/更新虚拟 `Node` 对象时：
- `spec.unschedulable: true`
- `spec.taints`: `[{key: "node.basalt.io/network-only", effect: "NoSchedule"}]`
- `metadata.labels`: `node.kubernetes.io/exclude-from-external-load-balancers: "true"`, `node.basalt.io/role: "network-bridge"`
- **不运行 `kubelet` 且不将 `Ready` Condition 置为 `True`**（Flannel `kube-subnet-mgr` 仅监听 `Node` 的 `podCIDR` 与 `flannel.alpha.coreos.com/*` 注解，不要求 `Ready=True`）；若集群运行了可能清理 `NotReady` 节点的 Cloud Controller Manager（CCM），显式记录为配置选项或切换 `calico`/`cilium` 原生 CRD / `wireguard` 驱动。

### 5.4 `SafetyGuard` 路由所有权与自动回收
- 所有由 `basalt-net-bridge` 写入的路由必须携带 `Protocol = 188`（`RTPROT_BASALT`）；
- 写入前校验：① 目标前缀必须完全包含在 `scope.allowedPodCIDRs` 或 `scope.allowedServiceCIDRs` 内；② 拒绝 `0.0.0.0/0` 或任何与宿主机物理网卡网段重叠的前缀；
- 启动时与收到 `SIGTERM`/`SIGINT` 时，只扫描并清理 `Protocol == 188` 的残留路由与自建虚拟网卡/IPVS 规则，**绝不触碰宿主机默认路由、Docker 网桥或 BIRD 路由**。

### 5.5 与 Keepalived 联动实现集群断链自动切 VIP
外部 LB 上的 Keepalived 配置 `vrrp_script` 探测 `basalt-net-bridge` 本地健康端点：
```text
vrrp_script chk_basalt_bridge {
    script "/usr/bin/curl -fsS --max-time 1 http://127.0.0.1:19090/healthz"
    interval 2
    fall 2
    rise 2
    weight -30
}
```
若 `LB-1` 到集群 APIServer 或数据面隧道失联，`/healthz` 返回 `503`，Keepalived 自动将 `LB-1` 优先级降权 30，对外 VIP `10.216.8.88` 秒级漂移至健康的 `LB-2`！

---

## 6. 安全模型与最小权限配置

### 6.1 Basalt 宿主机运行命令（零 `--privileged`）
```bash
sudo basalt run -d --name net-bridge \
  --network host \
  --cap-add NET_ADMIN --cap-add NET_RAW \
  --memory 256m --cpu 1 \
  -v /etc/basalt-net-bridge:/etc/basalt-net-bridge \
  --image <registry>/basalt-net-bridge:v0.1 \
  -- /usr/local/bin/basalt-net-bridge --config /etc/basalt-net-bridge/config.yaml
```
- 生效能力严格锁定为 `CapEff = CapBnd = CapAmb = 0000000000003000`（`NET_ADMIN` + `NET_RAW`），`NoNewPrivs = 1`，`Seccomp = 2`（放行 `AF_NETLINK` / `AF_PACKET`），零 `CAP_SYS_ADMIN`、零 `CAP_BPF`。

### 6.2 集群侧最小 RBAC
```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: basalt-net-bridge-lb-1
rules:
  - apiGroups: [""]
    resources: ["nodes", "services"]
    verbs: ["get", "list", "watch"]
  - apiGroups: ["discovery.k8s.io"]
    resources: ["endpointslices"]
    verbs: ["get", "list", "watch"]
  - apiGroups: [""]
    resources: ["nodes"]
    resourceNames: ["basalt-vnode-lb-1"]
    verbs: ["create", "get", "patch", "update", "delete"]
  - apiGroups: ["crd.projectcalico.org"]
    resources: ["ipamblocks", "blockaffinities", "bgpconfigurations", "bgppeers"]
    verbs: ["get", "list", "watch"]
```

### 6.3 保护集群内 AI 沙箱（多租户微隔离）
在集群侧通过 `NetworkPolicy` / `CiliumNetworkPolicy` 显式禁止虚拟网络节点回程网段（`10.42.254.0/24`）访问 `agent-sandboxes`（`basalt-microvm`）与内部数据库命名空间，实现**控制面（`scope.allowedNamespaces`）+ 数据面（`NetworkPolicy`）双保险**。
