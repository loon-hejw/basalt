# Basalt K8s Runtime (Frozen)

> **Status: Maintenance / Frozen** — These components remain compiled, boundary-tested, and buildable via `Makefile`, and are intentionally kept stable without active feature churn while active development focuses on **Basalt Sandbox**, **Basalt CI**, and **Basalt SLB**.

## Components

- `cmd/basalt-k8s-controller`: Kubernetes `agent-sandbox` CRD controller (`make k8s-controller`).
- `cmd/containerd-shim-basalt-v2`: containerd shim v2 runtime (`make containerd-shim`).
- `cmd/basalt-microvm-oci`: OCI microVM Pod runtime (`make containerd-shim`).
