# Basalt Sandbox — AI Agent Sandbox Platform

**Basalt Sandbox** (`basalt-sandbox`) is a self-hosted AI Agent Sandbox platform built on the Basalt virtualization and containerization substrate. It gives AI coding, browser, and RL agents isolated, repeatable workspaces with sub-second warm claims, memory checkpoints/rewind, cross-node rollouts, MCP, and Python/TypeScript SDKs.

## 1-Minute Quickstart (Local All-in-One + Web Console)

Run a single process with local state, HTTP API, Unix socket, MCP, and the embedded Web Console — **no PostgreSQL or mTLS certificates required**:

```sh
make sandbox
./bin/native/basalt-sandbox up
```

Open **`http://127.0.0.1:8080/console/`** to launch sandboxes, run commands, browse/edit workspace files, inspect checkpoints, and copy ready-to-run SDK / MCP snippets.

Or connect immediately from Python:

```python
from basalt import Client

client = Client("http://127.0.0.1:8080")  # or Client.local()
sb = client.create({"kind": "session"})
print(client.run_code(sb["id"], "print(6 * 7)")["stdout"])
client.remove(sb["id"])
```

## Declarative Project Workflow

```sh
basalt-sandbox init --template code-interpreter   # or default | browser
basalt-sandbox project up
basalt-sandbox project status
basalt-sandbox project down
```

## Drivers & Isolation

| Driver | Host | Isolation | Key Capabilities |
| --- | --- | --- | --- |
| `container` | Linux (userns + cgroup v2) | Namespaces, OverlayFS, XFS quota, egress proxy | Fast OCI sandboxes, PTY, workspace sync, preview |
| `microvm` | Linux/KVM | Firecracker microVM + dedicated Linux kernel | Memory `pause`/`resume`, `checkpoint`/`rewind`, memory `fork`, cross-node RL rollouts |
| `native` | Apple Silicon macOS | Seatbelt (+ optional `vz` helper) | Offline local agent workspace & MCP |

## Production Cluster & Multi-Cell Fleet

Production deployments share the exact same HTTP v1 API, SDKs, MCP transport, and embedded Web Console (protected by Bearer tokens + mTLS):

```sh
basalt-sandbox server --config /etc/basalt/server.json   # Control plane + Web Console
sudo basalt-sandbox worker --config /etc/basalt/worker.json
basalt-sandbox router --listen :8080 --cells /etc/basalt/cells.json  # Multi-cell rollout fanout
```

Remote CLI operations:

```sh
basalt-sandbox --server "$BASALT_SERVER" claim python
basalt-sandbox --server "$BASALT_SERVER" checkpoint "$id" --name before-refactor
basalt-sandbox --server "$BASALT_SERVER" rollout publish "$cp_id"
basalt-sandbox --server "$BASALT_SERVER" rollout clone "$cp_id" --count 32 --ttl 300
basalt-sandbox --server "$BASALT_SERVER" rollout exec "$batch_id" -- pytest -q
basalt-sandbox --server "$BASALT_SERVER" rollout destroy "$batch_id"
```

## Deeper Guides

- [Python & TypeScript SDK Reference](../../sdk/README.md) (`Client`, `BrowserSession`, `RolloutPool`)
- [Cluster Operations, Offline Bundles & Benchmarks](../../sandbox/README.md)
- [Egress Policy & Credentials](../../sandbox/POLICY.md)
- [OpenAPI v1 Contract](../../docs/openapi.yaml)
