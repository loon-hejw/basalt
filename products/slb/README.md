# Basalt SLB — Kubernetes Front-end External Load Balancer

**Basalt SLB** (`basalt-slb`) turns standard Linux edge/LB nodes into a high-availability Kubernetes front-end Load Balancer (SLB) that bridges external VIPs directly to Kubernetes Pod/Service data planes **without installing `kubelet`, `kube-proxy`, or NodePort hops**.

## Architecture

- **Virtual K8s Network Node**: Registers a dedicated virtual node and reconciles CNI tunnels/routes (`auto`, Flannel VXLAN/host-gw, Calico VXLAN/IPIP, BGP/BIRD2, WireGuard, Cilium external, Kube-OVN gateway).
- **Route Safety Guard**: Tags all managed kernel routes with `RTPROT_BASALT=188` and blocks overlaps with host management subnets.
- **Service & Proxy Plane**: Syncs Kubernetes `Service` / `EndpointSlice` objects into local `kube-ipvs0` IPVS virtual servers and/or HAProxy upstreams, plus optional cluster DNS forwarding.
- **HA VIP Integration**: Exposes `/healthz` and `/metrics` for Keepalived `vrrp_script` automatic VIP failover.

## Quickstart

```sh
make slb GOARCH=amd64

# 1. Generate a consistent SLB deployment bundle (slb.yaml, keepalived.conf, haproxy.cfg, rbac.yaml, networkpolicy, systemd unit)
basalt-slb init --vip 10.216.8.88 --interface eth0 --vnode basalt-slb-1 --cni auto --out ./slb-bundle

# 2. Validate configuration & route safety rules
basalt-slb check --config ./slb-bundle/slb.yaml
basalt-slb doctor --config ./slb-bundle/slb.yaml

# 3. Start the SLB daemon on the edge node (least-privilege CAP_NET_ADMIN + CAP_NET_RAW)
basalt-slb serve --config /etc/basalt-slb/slb.yaml

# 4. Inspect live operational status
basalt-slb status --addr http://127.0.0.1:19090
```

## Reference Docs

- [ADR-0004: Universal Virtual K8s Network Node](../../docs/adr/0004-universal-virtual-k8s-network-node.md)
- [Basalt SLB / Net-Bridge Architecture Design](../../docs/specs/2026-12-22-basalt-net-bridge-design.md)
- [External LB + RKE2 Cilium BGP Deployment Guide](../../docs/plans/2026-12-22-external-lb-rke2-deployment-plan.md)
- [Reference Templates](../../templates/external-lb/README.md)
