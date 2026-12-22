# ADR-0004：通用虚拟 K8s 网络节点（`basalt-net-bridge`）——零 Kubelet 适配全主流 CNI 的外部 LB 集群直通底座

- **日期**：2026-12-22
- **状态**：Proposed
- **关联文档**：
  - [ADR-0001：将 basalt 定位为云原生与 AI 沙箱的共同基础底座](0001-cloud-native-and-ai-sandbox-substrate.md)
  - [ADR-0002：面向下一代 AI 智能体与云原生工作负载的 Phase 5–6 演进决策](0002-phase5-to-phase6-agent-substrate-evolution.md)
  - [ADR-0003：外部 LB 节点与 RKE2 集群内部网络（Service VIP / Pod CIDR）的 BGP 原生打通架构](0003-external-lb-and-cluster-network-interconnect.md)
  - [技术设计规范：`basalt-net-bridge` 通用虚拟 K8s 网络节点架构设计](../specs/2026-12-22-basalt-net-bridge-design.md)
  - [实施计划：`basalt-net-bridge` 分阶段研发与多 CNI 验证路线图](../plans/2026-12-22-basalt-net-bridge-implementation.md)

---

## 背景（Context）

[ADR-0003](0003-external-lb-and-cluster-network-interconnect.md) 解决了“新建/可配 BGP 的同机房 L3 直通集群”中外部 LB 与 K8s 网络的互联问题。但在真实的企业私有云与存量集群现场，经常同时存在更严苛的约束：
1. **跨三层网段且核心路由器不可改**：外部 LB 位于 `10.216.8.0/24`，K8s 节点位于 `10.216.20.0/24`，中间企业路由器既不支持也不允许配 BGP 或静态路由，导致纯三层 BGP 路由数据面无法穿越。
2. **底层虚拟化限制**：禁止 L2 ARP 宣告、混杂模式与 Multus 多网卡直挂。
3. **存量集群禁止侵入改造**：生产集群运行着 Flannel / RKE2 Canal（VXLAN）、Calico（VXLAN/IPIP）、Cilium 或 Kube-OVN，不允许重装 CNI，也不允许安装 MetalLB / Kube-VIP 等侵入组件。
4. **扁平数据面诉求**：希望保留集群外 LB 节点（`LB-1` / `LB-2` 托管对外 VIP `10.216.8.88`），**不在集群内再套一层 Ingress 代理**，也**不手工维护 NodePort 映射**，同时**绝不在外部 LB 节点上安装 `kubelet` 或把业务 Pod 调度到 LB 节点**。

本质洞察：一个 K8s 节点能直接访问集群内所有 Pod IP 与 Service ClusterIP，依赖的不是 `kubelet` / `containerd`，而是 **CNI 数据面隧道/路由元数据** + **Service/EndpointSlice 负载均衡表**。

---

## 决策（Decision）

### 1. 新增独立 Go 子模块 `cmd/basalt-net-bridge`
严格遵循 [ADR-0001](0001-cloud-native-and-ai-sandbox-substrate.md) 依赖边界：因需引入 `k8s.io/client-go` 与 `netlink`/`ipvs`，`cmd/basalt-net-bridge` 必须作为独立 Go submodule（与 `cmd/basalt-k8s-controller`、`cmd/containerd-shim-basalt-v2` 并列），**严禁污染 `cmd/basalt` 主二进制与 `internal/*` 共享运行时**，并纳入 `tests/depguard_test.go` 自动化门禁。

### 2. 四层插件化架构（控制面、数据面、服务面、安全护栏解耦）
1. **`VirtualNodeRegistrar`（虚拟网络节点注册层）**：在需要双向 Overlay 隧道回程的 CNI 中，向 K8s API 注册一个 `spec.unschedulable: true` + `node.basalt.io/network-only:NoSchedule` 污点 + `node.kubernetes.io/exclude-from-external-load-balancers: "true"` 的轻量虚拟网络节点（不运行 `kubelet`、不置 `Ready=True`，避免系统 DaemonSet 误调度），为其分配独立回程子网（如 LB-1 `10.42.254.0/25`、LB-2 `10.42.254.128/25`）。
2. **`CNIDriver`（多 CNI 插件适配层）**：尊重各 CNI 真实协议语义，绝不假设所有 Overlay 都可以用静态 `vxlan` 网卡伪造：
   - **`flannel-vxlan` / `flannel-hostgw`**（覆盖 Flannel 与 RKE2 默认 Canal）：纯 Go `netlink` 驱动管理 `flannel.1`（VNI=1, UDP 8472）+ Route/ARP/FDB，并在路由上绑定 `src <vnode-ip>` 实现零 SNAT 的 100% 对称回程。
   - **`calico-vxlan` / `calico-ipip`**：纯 Go `netlink` 驱动管理 `vxlan.calico`（VNI=4096, UDP 4789）或 `tunl0`（IP proto 4），同步 Calico `Node` 隧道注解与 `IPAMBlock`/`BlockAffinity`（或与官方 Calico Non-Cluster Host 互操作）。
   - **`bgp-bird`**（覆盖 Cilium Native/Tunnel BGP、Calico BGP、MetalLB BGP）：渲染并热重载 **BIRD2** 配置（零 `CAP_SYS_ADMIN`，自带严格前缀白名单与 ECMP `merge paths on`）。
   - **`cilium-external`**：显式处理 Cilium VXLAN/Geneve 头内 24-bit eBPF Security Identity 校验，通过 Cilium BGP 或官方 `CiliumExternalWorkload` CRD 合法接入，不伪造原始 VXLAN 帧。
   - **`kubeovn-gateway`**：显式处理 OVN Geneve TLV 元数据，对接 Kube-OVN Underlay `Subnet` / `VpcNatGateway` / External Gateway。
   - **`wireguard`（通用兜底驱动）**：针对私有/未知 CNI 或严格跨 VPC 防火墙环境，以 `NETLINK_GENERIC` 管理本机 `wg0` 对接集群内 2 副本轻量 WireGuard 网关 Pod。
3. **`ServicePlane`（CNI 无关的统一服务层）**：
   - **本地 IPVS 引擎**：只读 Watch 授权范围内的 `Service` + `EndpointSlice`，在外部 LB 本机维护 `kube-ipvs0` 与内核 IPVS 规则，使外部 Nginx/HAProxy 直接访问 **K8s ClusterIP**；
   - **外部代理热同步**：可选将健康 Pod IP 列表实时推送到 HAProxy Runtime API / Nginx upstream；
   - **可选 CoreDNS 转发**：将 `*.svc.cluster.local` 经打通的数据面转发至集群 CoreDNS `ClusterIP`。
4. **`SafetyGuard`（强制安全与作用域护栏）**：
   - 所有写入内核的路由统一打上专属协议号 **`RTPROT_BASALT = 188`**，启动/退出时仅清理自身路由，绝不误伤宿主机物理路由、Docker 网桥或 BIRD 路由；
   - 硬编码前缀白名单（强制拒绝 `0.0.0.0/0` 与宿主机物理网段），并支持 `--allow-namespaces` / `--allow-service-selector` 精准只透出指定业务网络。

### 3. Basalt 零 `--privileged` 运行契约与高可用联动
- `basalt-net-bridge` 编译为 `CGO_ENABLED=0` 静态二进制，在外部 LB 节点以 `basalt run --network host --cap-add NET_ADMIN --cap-add NET_RAW` 运行（`NoNewPrivs=1`、`Seccomp=2`、零 `CAP_SYS_ADMIN`、零 `CAP_BPF`）。
- 暴露本地 `/healthz`（仅当数据面隧道与首次 Informer 同步完成且心跳健康时返回 `200`）与 Prometheus `/metrics`，与 Keepalived `vrrp_script` 联动：一旦某台外部 LB 失联集群，Keepalived 自动降权并将对外 VIP 漂移至健康对端 LB。

---

## 后果与护栏（Consequences & Guardrails）

### 正面收益
- **全主流 CNI 统一接入体验**：外部 LB 节点运维人员使用统一的配置模型与二进制，即可跨三层路由器无缝对接 Flannel/Canal、Calico、Cilium、Kube-OVN 及任意存量集群。
- **零数据面套娃、零 Kubelet 污染**：外部 LB 直连 ClusterIP 或 Pod IP，不装 kubelet、不进调度域、不改存量集群 CNI。
- **多租户安全边界不退化**：集群侧通过 `NetworkPolicy` 封禁虚拟节点回程网段（`10.42.254.0/24`）访问 `agent-sandboxes` / `basalt-microvm`，RBAC 写权限用 `resourceNames` 锁死在自身单个虚拟节点。

### 风险与边界
- **需放行 CNI 隧道端口**：跨三层防火墙时需放行 `外部 LB ↔ K8s 节点` 的对应隧道端口（Flannel UDP `8472`、Calico UDP `4789` / IPIP `4`、WireGuard UDP `51820`）及外部 LB 到 K8s APIServer `6443`。
- **双机 HA 必须分配不重叠的回程网段**：例如 `LB-1` 使用 `10.42.254.0/25`（源 IP `10.42.254.1`），`LB-2` 使用 `10.42.254.128/25`（源 IP `10.42.254.129`），避免 Keepalived VIP 切换时 VTEP/路由冲突。
- **MTU 对齐**：Overlay 模式须按隧道开销正确设置虚拟网卡 MTU（VXLAN `1450`、IPIP `1480`、WireGuard `1420`），避免大包分片黑洞。
