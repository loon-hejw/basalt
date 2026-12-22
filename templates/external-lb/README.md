# External LB Templates (`basalt-net-bridge` + Keepalived + HAProxy)

This directory contains ready-to-adapt deployment templates for connecting external Linux LB nodes (holding a Keepalived VIP such as `10.216.8.88`) directly to a Kubernetes cluster's Pod/Service data plane without installing `kubelet`, `kube-proxy`, or an extra NodePort/Ingress hop.

## Files

- `basalt-net-bridge.yaml`: Configuration for `cmd/basalt-net-bridge` (`auto` CNI detection, virtual node registration, local `kube-ipvs0` ClusterIP sync, route guard, `/healthz` & `/metrics`).
- `keepalived.conf`: VRRP VIP configuration with `vrrp_script chk_basalt_bridge` polling `http://127.0.0.1:19090/healthz` so the VIP fails over automatically if the tunnel/BGP data plane loses peers.
- `haproxy.cfg`: Layer-7 reverse proxy binding the VIP and forwarding directly to Kubernetes `ClusterIP` (or included `proxySync` Pod IP backends).
- `rbac.yaml`: Minimal Kubernetes RBAC for `basalt-net-bridge` (read `nodes`, `services`, `endpointslices`; manage virtual `Node` object).
- `networkpolicy-isolate-sandboxes.yaml`: Default-deny `NetworkPolicy` ensuring external LB return CIDRs (`10.42.254.0/24`) cannot reach AI sandbox Pods in `agent-sandboxes`.

## Running with Basalt (Zero `--privileged`)

Build `basalt-net-bridge`:

```bash
make net-bridge GOARCH=amd64
```

Run inside an isolated Basalt host-network container with least-privilege capabilities:

```bash
basalt run --network host \
  --cap-add NET_ADMIN --cap-add NET_RAW \
  -v /etc/basalt-net-bridge:/etc/basalt-net-bridge:ro \
  <your-bridge-image> /usr/local/bin/basalt-net-bridge --config /etc/basalt-net-bridge/basalt-net-bridge.yaml
```
