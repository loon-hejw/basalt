# `basalt-net-bridge` 分阶段实施与多 CNI 验证计划

- **日期**：2026-12-22
- **关联 ADR**：[ADR-0004](../adr/0004-universal-virtual-k8s-network-node.md)
- **技术设计**：[`basalt-net-bridge` 通用虚拟 K8s 网络节点架构设计](../specs/2026-12-22-basalt-net-bridge-design.md)
- **目标**：分 4 个里程碑交付零 `--privileged`、严格满足 ADR-0001 依赖边界的 `cmd/basalt-net-bridge` 独立子模块，并在测试机 `10.216.189.152` 上完成跨不可改三层路由器的多 CNI 实机验收。

---

## Phase A：核心骨架 + Flannel/Canal（VXLAN & Host-GW）+ 本地 IPVS + 安全护栏（最高优先级）

### A.1 工程交付项
1. **独立子模块与门禁**：
   - 初始化 `cmd/basalt-net-bridge/go.mod`（`module github.com/hejw/basalt/cmd/basalt-net-bridge`，`CGO_ENABLED=0`）。
   - 在 [tests/depguard_test.go](file:///Users/hejw/project/likedocker/tests/depguard_test.go) 新增 `net-bridge` 边界校验，确保 `cmd/basalt` 与 `internal/*` 零污染。
2. **核心包实现**：
   - `internal/config`：解析并校验 `basalt-net-bridge.yaml`（含 `returnCIDR` 包含 `returnIP`、白名单非空校验）。
   - `internal/guard`：`SafetyGuard`（`RTPROT_BASALT = 188`、拒绝 `0.0.0.0/0` 与宿主机物理网段冲突、启动/退出自动 GC 残留路由）。
   - `internal/vnode`：`VirtualNodeRegistrar`（创建/更新 `unschedulable: true` + `NoSchedule` 污点 + `exclude-from-external-load-balancers` 的虚拟 `Node`，优雅退出注销）。
   - `internal/cni/flannel_linux.go`：实现 `flannel-vxlan`（`flannel.1` VNI=1 UDP 8472 + Route `src <returnIP>` + 永久 ARP + Bridge FDB）与 `flannel-hostgw`（直连 L3 路由），以及基于 `Node` 注解的 `Auto-Detector`。
   - `internal/serviceplane/ipvs_linux.go`：基于 `NETLINK_GENERIC` 编程本地 `kube-ipvs0` 与 IPVS 虚拟服务（`ClusterIP:Port → Ready PodIP:TargetPort`），严格受 `allowedNamespaces` 与 `serviceSelector` 过滤，支持优雅摘除（`weight=0`）。
   - `internal/health`：提供 `/healthz`（隧道就绪 + Informer 同步完成）与 Prometheus `/metrics`。
3. **单测覆盖**：
   - `guard_test.go`（前缀白名单、默认路由拒绝、物理网段冲突检测）
   - `flannel_test.go`（`flannel.alpha.coreos.com/backend-data` 解析与路由/FDB 计划计算）
   - `serviceplane_test.go`（命名空间/标签过滤、`EndpointSlice` 增删改与优雅摘除状态机）

### A.2 实机验收（在 `10.216.189.152` 上模拟真实“不可改企业三层路由器”环境）
在独立测试拓扑中新增一台 **`corp-router` 容器**，把网络严格切分为两个三层网段：
- **外部 LB 网段 `10.241.10.0/24`**：`ext-lb-1`（`.11`）、`ext-lb-2`（`.12`）、`ext-client`（`.50`），默认网关指向 `corp-router`（`10.241.10.1`）。
- **K8s 集群网段 `10.241.20.0/24`**：2 节点 Kind + **Flannel VXLAN**（模拟 RKE2 Canal），默认网关指向 `corp-router`（`10.241.20.1`）。
- **`corp-router` 不配任何 BGP，也不配任何 `10.42.0.0/16` / `10.43.0.0/16` 静态路由！**
- **验收门禁**：
  1. `basalt-net-bridge` 以 `basalt run --network host --cap-add NET_ADMIN --cap-add NET_RAW` 运行，`CapEff/Bnd/Amb = 0000000000003000`、`NoNewPrivs = 1`、`Seccomp = 2`；
  2. 外部 LB 直接 `curl http://<ClusterIP>:<port>` 与 `curl http://<PodIP>:<port>` 穿透 `corp-router` 返回 `200 OK`，且回程 100% 走对称 VXLAN（零 SNAT）；
  3. 未在 `allowedNamespaces` / `serviceSelector` 内的 Service 不出现在本地 IPVS 表中；`agent-sandboxes` Pod 被 `NetworkPolicy` 拦截；
  4. `SIGTERM` 退出 `basalt-net-bridge` 后，`ip route show proto 188` 为空，`kube-ipvs0` 与 `flannel.1` 干净移除，宿主机默认路由零受损。

---

## Phase B：Calico（VXLAN / IPIP）与 BIRD2 BGP 统一驱动

### B.1 工程交付项
1. `internal/cni/calico_linux.go`：
   - 实现 `calico-vxlan`（`vxlan.calico`, VNI 4096, UDP 4789）与 `calico-ipip`（`tunl0`, IP proto 4, MTU 1480）；
   - Watch `Node` 的 `projectcalico.org/*` 隧道注解与 `IPAMBlock`/`BlockAffinity` CRD；
   - 支持双模式回程：虚拟 Calico 隧道节点注册，或与官方 Calico Non-Cluster Host 协同。
2. `internal/cni/bgp_bird.go`：
   - 将 [ADR-0003](../adr/0003-external-lb-and-cluster-network-interconnect.md) 中已验证的 **BIRD2** 配置纳入统一控制面：自动发现 K8s Worker 节点 IP，动态渲染带 `cluster_in` 前缀过滤与 `merge paths on` 的 `/etc/bird.conf` 并调用 `birdc configure` 无损热更新（零 `CAP_SYS_ADMIN`）。
   - 同时覆盖 **Cilium Native/Tunnel BGP**、**Calico BGP** 与 **MetalLB BGP**。

### B.2 验收门禁
- 跨 `corp-router` 的 **Calico VXLAN** 与 **Calico IPIP** 集群实测外部 LB 零 kubelet 直连 ClusterIP 与 Pod IP；
- **Cilium BGP** 集群实测 `bgp-bird` 驱动自动增删 K8s Worker Peer 后热更新 BIRD2 配置不中断现有 BGP 会话。

---

## Phase C：通用 WireGuard 兜底驱动、Cilium/Kube-OVN 适配、Proxy Sync 与 DNS 转发

### C.1 工程交付项
1. `internal/cni/wireguard_linux.go` + 集群侧 2 副本 HA WireGuard 网关 Deployment 清单：
   - 外部 LB 经 `NETLINK_GENERIC` 管理 `wg0`（MTU 1420），支持跨云/NAT/任意未知或私有 CNI（含 Cilium Tunnel、Kube-OVN Geneve）。
2. `internal/cni/cilium_ext.go` 与 `internal/cni/kubeovn.go`：
   - 对 Cilium Tunnel 模式自动提示/引导使用 `bgp-bird` 或 `CiliumExternalWorkload` CRD；
   - 对 Kube-OVN 提供 Underlay `Subnet` 路由同步与 `VpcNatGateway` 接入适配器。
3. `internal/serviceplane/proxy_sync.go` 与 `dns_forward.go`：
   - 支持通过 HAProxy Runtime API / Nginx upstream 自动热同步健康 Pod IP；
   - 支持本地 CoreDNS Stub 转发（`*.svc.cluster.local` → 集群 CoreDNS `ClusterIP`）。
4. **Keepalived 健康联动**：验证断掉 `LB-1` 的 `basalt-net-bridge` 或 APIServer 连通性后，`/healthz` 返回 `503` 触发 Keepalived 在 `< 5s` 内将 VIP 漂移到 `LB-2`。

---

## Phase D：打包发布、外部 LB 编排模板与全矩阵验收

1. 在 [Makefile](file:///Users/hejw/project/likedocker/Makefile) 新增 `net-bridge` 构建目标（`CGO_ENABLED=0 GOOS=linux GOARCH=amd64|arm64` 静态构建 `bin/linux-$(GOARCH)/basalt-net-bridge`）。
2. 新增 `templates/external-lb/` 标准部署套件：
   - `basalt-net-bridge.yaml` 示例配置
   - `keepalived.conf`（含 `chk_basalt_bridge` 联动脚本）
   - `haproxy.cfg`（支持 ClusterIP / Pod IP 两种上游）
   - `systemd` 托管 `basalt run` 单元文件与最小 RBAC / `NetworkPolicy` YAML。
3. 完成多 CNI 验收矩阵并更新 [docs/README.md](../README.md) 状态。
