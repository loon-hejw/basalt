# RKE2 Cilium BGP + Basalt 外部 LB 标准化部署实施计划

- **日期**：2026-12-22
- **关联 ADR**：[ADR-0003](../adr/0003-external-lb-and-cluster-network-interconnect.md)
- **架构设计**：[外部 LB 节点与 RKE2 集群内部网络打通架构设计](../specs/2026-12-22-external-lb-cluster-interconnect-design.md)
- **目标**：在同机房/同 VPC L3 可达环境下，落地一套生产可用的 **RKE2（Cilium BGP + Basalt 双 RuntimeClass）↔ 外部 LB（Basalt 托管 Keepalived + FRR + HAProxy）** 互联方案，同时验证 **Service VIP 直通（模式 A）** 与 **Pod IP 直通（模式 B）**。

---

## Phase 0：前置规划与 IPAM 分配

在实施前锁定以下互不重叠的地址段与 ASN（示例值，按实际机房调整）：

| 项目 | 示例规划值 | 说明 |
| :--- | :--- | :--- |
| 外部 LB 节点 IP | `192.168.10.11`（LB-1）、`192.168.10.12`（LB-2） | 位于 K8s 集群之外，安装 `basalt` |
| 外部对外 VIP（Keepalived） | `192.168.10.100/24` | 客户端访问入口，在 LB-1/LB-2 间漂移 |
| 外部 LB BGP ASN | `65000` | FRR 使用的私有 ASN |
| RKE2 节点网段 | `192.168.20.0/24`（如 `.21`, `.22`, `.23`） | 与外部 LB 节点 L3 可达 |
| RKE2 集群 BGP ASN | `65001` | Cilium / Calico 使用的私有 ASN |
| K8s Pod CIDR | `10.42.0.0/16`（单节点 `/24`） | Cilium Native Routing |
| K8s Service ClusterIP CIDR | `10.43.0.0/16` | 集群内部 ClusterIP |
| 内部 LoadBalancer VIP 池 | `10.44.0.0/24` | Cilium BGP 通告给外部 LB 的 Service VIP 池（模式 A） |

防火墙放行清单（外部 LB ↔ RKE2 节点）：
- TCP `179`（BGP）、UDP `3784` / `4784`（BFD）
- VRRP 协议 `112`（仅 LB-1 ↔ LB-2 之间）
- 业务流量端口（外部 LB → 集群 Pod CIDR / LB VIP 池，及回程路由）

---

## Phase 1：外部 LB 节点初始化（Sysctl + Basalt 零特权容器栈）

### 1.1 配置宿主机内核参数（LB-1 与 LB-2 均执行）

```bash
cat <<'EOF' | sudo tee /etc/sysctl.d/99-basalt-ext-lb.conf
net.ipv4.ip_nonlocal_bind = 1
net.ipv4.fib_multipath_hash_policy = 1
net.ipv4.ip_forward = 1
EOF
sudo sysctl --system
```

### 1.2 部署 Keepalived（托管外部 VIP）

准备 `/etc/keepalived/keepalived.conf`（LB-1 为 `MASTER` priority `100`，LB-2 为 `BACKUP` priority `90`），以 Basalt 细粒度能力容器启动（**无需 `--privileged`**）：

```bash
sudo basalt run -d --name keepalived \
  --network host \
  --cap-add NET_ADMIN --cap-add NET_RAW \
  --memory 128m --cpu 0.5 \
  -v /etc/keepalived/keepalived.conf:/etc/keepalived/keepalived.conf \
  --image <registry>/keepalived:2.3 \
  -- /usr/sbin/keepalived -n -l -f /etc/keepalived/keepalived.conf
```

### 1.3 部署 BIRD2（实测首选，零 `CAP_SYS_ADMIN`；与 RKE2 Cilium 建 BGP 写内核 ECMP FIB）

> **实机验证提示**：FRR 10 的 `privs_init()` 硬编码申请 `CAP_SYS_ADMIN`，在 Basalt 零 `CAP_SYS_ADMIN` 容器中会被内核拒绝；**BIRD2（2.15+）** 仅需 `NET_ADMIN` + `NET_RAW` + `NET_BIND_SERVICE` 即可完整支持 BGP + ECMP + 前缀白名单过滤（已在 `10.216.189.152` 实测通过）。

准备 `/etc/bird.conf`（LB-1 路由 ID `192.168.10.11`，LB-2 改为 `192.168.10.12`）：

```text
router id 192.168.10.11;

protocol device {
    scan time 10;
}

protocol kernel {
    ipv4 {
        import none;
        export where net ~ [ 10.44.0.0/24+, 10.42.0.0/16+ ];
    };
    merge paths on;
}

filter cluster_in {
    if net ~ [ 10.44.0.0/24+, 10.42.0.0/16+ ] then accept;
    reject;
}

template bgp rke2_worker {
    local 192.168.10.11 as 65000;
    hold time 9;
    keepalive time 3;
    password "<BGP_MD5_SECRET>";
    ipv4 {
        import filter cluster_in;
        export none;
    };
}

protocol bgp worker1 from rke2_worker { neighbor 192.168.20.21 as 65001; }
protocol bgp worker2 from rke2_worker { neighbor 192.168.20.22 as 65001; }
protocol bgp worker3 from rke2_worker { neighbor 192.168.20.23 as 65001; }
```

使用 Basalt 启动 BIRD2（零 `CAP_SYS_ADMIN`）：

```bash
sudo basalt run -d --name bird \
  --network host \
  --cap-add NET_ADMIN --cap-add NET_RAW --cap-add NET_BIND_SERVICE \
  --memory 256m --cpu 1 \
  -v /etc/bird.conf:/etc/bird.conf \
  --image <registry>/bird:2.15-alpine \
  -- bird -f -c /etc/bird.conf
```

> 若外部 LB 宿主机运行的是系统原生 FRR（非容器或特权环境），原 FRR 配置仍可等价使用。

### 1.4 部署 HAProxy（支持模式 A Service VIP 与模式 B Pod IP 转发）

准备 `/etc/haproxy/haproxy.cfg` 示例：

```text
global
    log stdout format raw local0
    maxconn 50000

defaults
    mode http
    timeout connect 3s
    timeout client  30s
    timeout server  30s

# 模式 A：直接转发至 Cilium BGP 通告的内部 Service VIP（ECMP + Local，零端点同步）
frontend https_in
    bind 192.168.10.100:443
    mode tcp
    default_backend k8s_gateway_svc_vip

backend k8s_gateway_svc_vip
    mode tcp
    # 透传真实客户端 IP 给集群内 Envoy/Ingress；内核 FIB 自动 ECMP 到各健康 K8s 节点
    server rke2-gateway 10.44.0.10:443 check send-proxy-v2

# 模式 B（按需）：当外部 LB 需直连 Pod IP 时，直接指向 10.42.x.y（路由已由 FRR 写入 FIB）
# backend direct_pod_app
#     option httpchk GET /healthz
#     server pod-1 10.42.1.15:8080 check
```

使用 Basalt 启动 HAProxy：

```bash
sudo basalt run -d --name haproxy \
  --network host \
  --cap-add NET_BIND_SERVICE --cap-add SETUID --cap-add SETGID \
  --memory 512m --cpu 2 \
  -v /etc/haproxy/haproxy.cfg:/usr/local/etc/haproxy/haproxy.cfg \
  --image <registry>/haproxy:3.0-alpine \
  -- haproxy -W -db -f /usr/local/etc/haproxy/haproxy.cfg
```

---

## Phase 2：RKE2 集群部署（Cilium BGP + Basalt 双 RuntimeClass）

### 2.1 RKE2 Server 配置（`/etc/rancher/rke2/config.yaml`）

```yaml
cni: cilium
disable-kube-proxy: true
cluster-cidr: 10.42.0.0/16
service-cidr: 10.43.0.0/16
tls-san:
  - 192.168.10.100
```

### 2.2 Cilium Native Routing + BGP HelmChartConfig（`/var/lib/rancher/rke2/server/manifests/rke2-cilium-config.yaml`）

```yaml
apiVersion: helm.cattle.io/v1
kind: HelmChartConfig
metadata:
  name: rke2-cilium
  namespace: kube-system
spec:
  valuesContent: |-
    kubeProxyReplacement: true
    routingMode: native
    autoDirectNodeRoutes: true
    ipv4NativeRoutingCIDR: 10.42.0.0/16
    bgpControlPlane:
      enabled: true
    # 若外部 LB 网段不希望在集群回包时触发 SNAT，可启用 ipMasqAgent 并排除 192.168.10.0/24
    ipMasqAgent:
      enabled: true
      config:
        nonMasqueradeCIDRs:
          - 10.42.0.0/16
          - 192.168.10.0/24
```

### 2.3 Cilium BGP 与内部 Service VIP Pool CRDs

创建 BGP MD5 Secret 后应用以下资源：

```yaml
apiVersion: cilium.io/v2alpha1
kind: CiliumLoadBalancerIPPool
metadata:
  name: internal-lb-pool
spec:
  blocks:
    - cidr: 10.44.0.0/24
---
apiVersion: cilium.io/v2alpha1
kind: CiliumBGPAdvertisement
metadata:
  name: advertise-svc-and-pods
  labels:
    advertise: external-lb
spec:
  advertisements:
    - advertisementType: PodCIDR
    - advertisementType: Service
      service:
        addresses:
          - LoadBalancerIP
      selector:
        matchLabels:
          expose.basalt.io/external-lb: "true"
---
apiVersion: cilium.io/v2alpha1
kind: CiliumBGPPeerConfig
metadata:
  name: external-lb-peer
spec:
  timers:
    connectRetryTimeSeconds: 5
    holdTimeSeconds: 9
    keepAliveTimeSeconds: 3
  ebgpMultihop: 4
  authSecretRef: bgp-md5-auth
  families:
    - afi: ipv4
      safi: unicast
      advertisements:
        matchLabels:
          advertise: external-lb
---
apiVersion: cilium.io/v2alpha1
kind: CiliumBGPClusterConfig
metadata:
  name: rke2-to-external-lb
spec:
  nodeSelector:
    matchExpressions:
      - key: node-role.kubernetes.io/control-plane
        operator: DoesNotExist
  bgpInstances:
    - name: rke2-instance
      localASN: 65001
      peers:
        - name: lb-1
          peerASN: 65000
          peerAddress: 192.168.10.11
          peerConfigRef:
            name: external-lb-peer
        - name: lb-2
          peerASN: 65000
          peerAddress: 192.168.10.12
          peerConfigRef:
            name: external-lb-peer
```

### 2.4 暴露示例 Service（模式 A）与多租户沙箱隔离策略

```yaml
apiVersion: v1
kind: Service
metadata:
  name: ingress-gateway
  namespace: ingress-system
  labels:
    expose.basalt.io/external-lb: "true"
spec:
  type: LoadBalancer
  loadBalancerIP: 10.44.0.10
  externalTrafficPolicy: Local
  selector:
    app: ingress-gateway
  ports:
    - name: https
      port: 443
      targetPort: 8443
---
# 保护 agent-sandbox / basalt-microvm 多租户命名空间，禁止外部 LB 网段直连
apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata:
  name: deny-external-lb-to-sandboxes
  namespace: agent-sandboxes
spec:
  endpointSelector: {}
  ingressDeny:
    - fromCIDR:
        - 192.168.10.0/24
```

### 2.5 Basalt 双 RuntimeClass 注册（与 RKE2 内置 containerd 对齐）
在各 RKE2 节点配置 `/var/lib/rancher/rke2/agent/etc/containerd/config.toml.tmpl` 注册 `io.containerd.basalt.v2`（分别指向 `basalt-oci` 与 `basalt-microvm-oci`），并创建 `basalt-container` / `basalt-microvm` 两个 `RuntimeClass` 与 `basalt-k8s-controller` Deployment。

---

## Phase 3：实机验收与故障演练门禁

在目标测试环境按顺序逐项验收：

### 1. BGP 建连与路由表校验（外部 LB 节点）
```bash
sudo basalt exec frr -- vtysh -c "show bgp ipv4 unicast summary"
sudo basalt exec frr -- vtysh -c "show bfd peers"
ip route show proto bgp
```
- **通过标准**：所有 RKE2 Worker Peer 处于 `Established`，`ip route show proto bgp` 可见 `10.44.0.10` 的多路径 ECMP 路由及各节点 `10.42.x.0/24` Pod CIDR 路由，且无 `0.0.0.0/0` 等越界前缀。

### 2. 模式 A（Service VIP）与模式 B（Pod IP）连通性校验
- **模式 A**：在客户端访问 `https://192.168.10.100`，确认请求命中集群内 `ingress-gateway` 并通过 PROXY Protocol v2 / `X-Forwarded-For` 看到真实客户端源 IP；抓包确认无跨节点二次转发。
- **模式 B**：在外部 LB 节点直接执行 `curl -sS http://<pod-ip>:<port>/healthz`，确认 L3 直通 Pod IP 且回程对称。

### 3. Basalt 零 `--privileged` 安全基线校验
```bash
for name in keepalived frr haproxy; do
  pid=$(sudo basalt inspect "$name" | jq -r '.pid')
  echo "=== $name (supervisor=$pid) ==="
  sudo basalt exec "$name" -- grep -E '^(CapInh|CapPrm|CapEff|CapBnd|CapAmb|NoNewPrivs|Seccomp):' /proc/self/status
done
```
- **通过标准**：
  - `keepalived`：`CapEff/CapBnd/CapAmb = 0000000000003000`、`NoNewPrivs: 1`、`Seccomp: 2`。
  - `frr` / `haproxy`：仅包含各自白名单能力，不含 `CAP_SYS_ADMIN`，`NoNewPrivs: 1`、`Seccomp: 2`。
  - 从外部 LB 节点尝试 `curl` 访问 `agent-sandboxes` 命名空间内的 `basalt-microvm` Pod IP，被 `CiliumNetworkPolicy` 拒绝。

### 4. 高可用故障注入演练
- **外部 LB 切换**：停止活跃 LB-1 上的 `keepalived`（`sudo basalt stop keepalived`），确认外部 VIP `192.168.10.100` 在 `< 3s` 内漂移至 LB-2，客户端请求迅速恢复。
- **K8s 节点故障**：关停或断开一台 RKE2 Worker 节点，确认外部 LB 上 BFD 在 `< 1s` 内摘除该节点 ECMP 下一跳，无持续 502/超时。
- **Pod 缩容摘除**：将某节点上的 `ingress-gateway` Pod 驱逐，确认 Cilium 自动撤销该节点对 `10.44.0.10/32` 的 BGP 通告。

---

## 附录：Calico BGP 替代配置要点
若 RKE2 使用 `--cni=calico` 替代 Cilium：
1. 在 `Installation` CRD 中设置 `encapsulation: None`（同二层）或 `VXLANCrossSubnet`。
2. 配置 `BGPConfiguration`（`asNumber: 65001`，`serviceLoadBalancerIPs: [{cidr: 10.44.0.0/24}]` 或 `serviceClusterIPs: [{cidr: 10.43.0.0/16}]`）。
3. 创建 `BGPPeer` 指向 `192.168.10.11` 与 `192.168.10.12`（`asNumber: 65000`，`password` 引用对应 Secret），外部 LB 侧 FRR / Keepalived / HAProxy 配置与 Phase 1 完全一致，无需改动。
