# Basalt

[English](README.md) · **中文**

**Basalt** 是一套以**虚拟化与容器化底座**为核心的云原生与 AI 基础设施产品套件（统一封装 Linux namespaces/cgroups/OverlayFS、Firecracker 微虚拟机、macOS Seatbelt/VZ、出口策略代理、内容寻址工作区与内存快照），面向不同场景收口为清晰独立的产品线。

```
┌──────────────────────────────────────────────────────────────────────────────┐
│                       BASALT 云原生与 AI 产品套件                              │
├──────────────────────┬───────────────────────┬───────────────────┬───────────┤
│  Basalt Sandbox (GA) │   Basalt CI (活跃)     │ Basalt SLB (活跃)  │ K8s RT   │
│  basalt-sandbox      │   basalt-ci           │ basalt-slb        │ (冻结维护) │
│  AI Agent 沙箱平台    │   工程 CI/CD 流水线与  │ K8s 前置外部 LB / │ k8s-ctrl  │
│  内置控制台、MCP、    │   受限 OCI 容器引擎    │ 虚拟 CNI 网络节点  │ shim-v2   │
│  检查点回退、RL 集群  │                       │                   │ microvm   │
├──────────────────────┴───────────────────────┴───────────────────┴───────────┤
│  共享虚拟化与容器化底座 (internal/*)                                           │
└──────────────────────────────────────────────────────────────────────────────┘
```

## 产品矩阵

| 产品线 | 命令入口 | 定位与核心能力 | 产品文档 |
| --- | --- | --- | --- |
| **Basalt Sandbox** *(首个 GA)* | `basalt-sandbox` | 自托管 AI Agent 沙箱平台（代码执行、Browser CDP、RL Rollout），支持一键本地模式（`up`）、内置 Web 控制台、MCP、Python/TS SDK 及多节点集群 | [products/sandbox/README.md](products/sandbox/README.md) |
| **Basalt CI** | `basalt-ci` | 工程 CI/CD 整合工具：YAML 流水线执行、锁文件依赖缓存、受限 OCI 容器与镜像/卷管理 | [products/ci/README.md](products/ci/README.md) |
| **Basalt SLB** | `basalt-slb` | K8s 前置外部负载均衡（SLB）：零 `kubelet` 虚拟 K8s 网络节点，打通主流 CNI、IPVS、HAProxy 与 Keepalived VIP | [products/slb/README.md](products/slb/README.md) |
| **K8s Runtime** *(冻结态)* | `basalt-k8s-controller`、`containerd-shim-basalt-v2`、`basalt-microvm-oci` | K8s CRD 控制器与 containerd 微虚拟机运行时（当前冻结维护） | [products/k8s-runtime/README.md](products/k8s-runtime/README.md) |

## 快速上手

### 1. Basalt Sandbox（1 分钟本地启动 + 内置 Web 控制台）

```sh
make sandbox
./bin/native/basalt-sandbox up
# 浏览器打开 http://127.0.0.1:8080/console/
```

### 2. Basalt CI（工程流水线与容器引擎）

```sh
make ci
./bin/native/basalt-ci init --lang go --out pipeline.yaml
./bin/native/basalt-ci run pipeline.yaml
```

### 3. Basalt SLB（K8s 前置外部 LB）

```sh
make slb GOARCH=amd64
basalt-slb init --vip 10.216.8.88 --interface eth0 --vnode basalt-slb-1 --out ./slb-bundle
basalt-slb check --config ./slb-bundle/slb.yaml
```

### 构建整套套件

```sh
make suite     # 构建 basalt-sandbox、basalt-ci、basalt-slb 及 basalt 套件总入口
make test vet  # 运行测试与静态检查
```

## SDK、架构文档与实验区

- **客户端 SDK**：[Python 与 TypeScript SDK 文档](sdk/README.md)（`Client`、`Client.local`、`BrowserSession`、`RolloutPool`）
- **API 契约与架构**：[OpenAPI v1](docs/openapi.yaml) · [架构与设计文档索引](docs/README.md)
- **实验性原型区**：尚未端到端接线的桌面/移动端 GUI 原型（`desktopvm`、`android`、Windows 客机代理）已隔离至 [experimental/README.md](experimental/README.md)。

## 许可

Basalt 采用 [Apache 许可证 2.0](LICENSE)。
