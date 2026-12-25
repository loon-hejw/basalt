# Basalt CI — Engineering CI/CD Pipeline Runner & Container Engine

**Basalt CI** (`basalt-ci`) is an engineering CI/CD runner and restricted OCI container engine built on the Basalt containerization substrate. Run identical YAML pipelines locally or on remote Basalt cluster workers with content-addressed dependency caches, egress policies, and reproducible stage logs.

## Quickstart

```sh
make ci
./bin/native/basalt-ci doctor
./bin/native/basalt-ci init --lang go --out pipeline.yaml
./bin/native/basalt-ci run pipeline.yaml
```

## Core Commands

| Command | Purpose |
| --- | --- |
| `basalt-ci init [--lang go\|python\|node\|java]` | Scaffold a starter `pipeline.yaml` with lockfile-keyed dependency caches |
| `basalt-ci run <pipeline.yaml> [--driver ...] [--server ...]` | Execute pipeline stages locally or remotely with streaming logs |
| `basalt-ci ls` / `inspect <id>` / `logs <id> [stage]` | Inspect historical pipeline runs and per-stage logs |
| `basalt-ci container run\|exec\|ps\|logs\|stop\|rm\|inspect\|volume` | Run and manage restricted OCI containers, `macvlan`/`bridge`/`host` networks, and idmapped volumes |
| `basalt-ci registry pull\|images\|rmi\|login\|logout\|image` | Pull, list, prune OCI images and manage registry credentials |
| `basalt-ci doctor` | Verify host cgroup v2, `nsenter`, `/etc/subuid`, KVM, or macOS Seatbelt readiness |

## Examples

- [Go CI Pipeline](../../examples/go-ci/README.md)
- [Python CI Pipeline](../../examples/python-ci/pipeline.yaml)
- [Node.js CI Pipeline](../../examples/node-ci/pipeline.yaml)
- [Java CI Pipeline](../../examples/java-ci/pipeline.yaml)
- [Dependency Caches & Egress Policy](../../sandbox/README.md#依赖缓存)
