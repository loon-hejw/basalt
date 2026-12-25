# Basalt

**English** · [中文](README.zh-CN.md)

**Basalt** is a Go cloud-native and AI infrastructure product suite built on a shared **virtualization & containerization substrate** (Linux namespaces/cgroups/OverlayFS, Firecracker microVMs, macOS Seatbelt/VZ, egress policy proxy, and content-addressed workspaces/snapshots).

```
┌──────────────────────────────────────────────────────────────────────────────┐
│                       BASALT CLOUD-NATIVE & AI SUITE                         │
├──────────────────────┬───────────────────────┬───────────────────┬───────────┤
│  Basalt Sandbox (GA) │   Basalt CI (Active)  │ Basalt SLB (Active)│ K8s RT   │
│  basalt-sandbox      │   basalt-ci           │ basalt-slb        │ (Frozen)  │
│  AI Agent Sandboxes  │   CI/CD Pipelines &   │ K8s Front-end     │ k8s-ctrl  │
│  Web Console, MCP,   │   Restricted OCI      │ External LB &     │ shim-v2   │
│  Checkpoints, RL     │   Container Engine    │ Virtual CNI Node  │ microvm   │
├──────────────────────┴───────────────────────┴───────────────────┴───────────┤
│  Shared Virtualization & Containerization Substrate (internal/*)             │
└──────────────────────────────────────────────────────────────────────────────┘
```

## Product Suite

| Product | Binary | Purpose | Guide |
| --- | --- | --- | --- |
| **Basalt Sandbox** *(Flagship GA)* | `basalt-sandbox` | Self-hosted AI Agent Sandbox platform (Code, Browser CDP, RL Rollouts) with 1-command local mode (`up`), embedded Web Console, MCP, Python/TS SDKs, and multi-node clusters | [products/sandbox/README.md](products/sandbox/README.md) |
| **Basalt CI** | `basalt-ci` | Engineering CI/CD pipeline runner & restricted OCI container/image/volume engine with lockfile dependency caches | [products/ci/README.md](products/ci/README.md) |
| **Basalt SLB** | `basalt-slb` | Kubernetes front-end external Load Balancer (SLB) & virtual CNI/IPVS/HAProxy/Keepalived network node without `kubelet` | [products/slb/README.md](products/slb/README.md) |
| **K8s Runtime** *(Frozen)* | `basalt-k8s-controller`, `containerd-shim-basalt-v2`, `basalt-microvm-oci` | Kubernetes CRD controller & containerd microVM shim (frozen maintenance) | [products/k8s-runtime/README.md](products/k8s-runtime/README.md) |

## Quickstart

### 1. Basalt Sandbox (1-minute local mode + Web Console)

```sh
make sandbox
./bin/native/basalt-sandbox up
# Open http://127.0.0.1:8080/console/
```

### 2. Basalt CI

```sh
make ci
./bin/native/basalt-ci init --lang go --out pipeline.yaml
./bin/native/basalt-ci run pipeline.yaml
```

### 3. Basalt SLB

```sh
make slb GOARCH=amd64
basalt-slb init --vip 10.216.8.88 --interface eth0 --vnode basalt-slb-1 --out ./slb-bundle
basalt-slb check --config ./slb-bundle/slb.yaml
```

### Build Entire Suite

```sh
make suite     # Builds basalt-sandbox, basalt-ci, basalt-slb, and basalt suite launcher
make test vet  # Run tests and static analysis
```

## SDKs, Architecture & Experimental

- **SDKs**: [Python & TypeScript SDKs](sdk/README.md) (`Client`, `Client.local`, `BrowserSession`, `RolloutPool`)
- **API Contract**: [OpenAPI v1](docs/openapi.yaml) · **Architecture & ADRs**: [docs/README.md](docs/README.md)
- **Experimental Prototypes**: Quarantined non-GA GUI/Mobile prototypes (`desktopvm`, `android`, Windows guest agent) live in [experimental/README.md](experimental/README.md).

## License

Basalt is licensed under the [Apache License, Version 2.0](LICENSE).
