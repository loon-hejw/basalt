# basalt 客户端

Python 3.9+ 和 TypeScript（Node.js 20+）客户端支持通过控制面 HTTPS v1 API、本地一键守护（`basalt-sandbox up` 暴露的 `http://127.0.0.1:8080`）或 Unix 套接字（`Client.local(...)` / `local://` / `unix://`）操作沙箱。以下示例从仓库根目录安装或打包。远程模式将 `BASALT_SERVER` 设为控制面的 HTTPS 地址，例如 `https://sandbox.example.com:8443`，将 `BASALT_TOKEN` 设为有 read、manage 和 execute 权限的令牌。示例中的 `nfs` 是部署时配置的存储名称。

## Python

```sh
python3 -m pip install ./sdk/python
```

```python
import os
import ssl
from basalt import Client

client = Client(os.environ["BASALT_SERVER"], os.environ["BASALT_TOKEN"],
                tls=ssl.create_default_context(cafile=os.getenv("BASALT_CA")))
task = client.create({"driver": "microvm", "storage": "nfs", "kind": "session"})
sid = task["id"]
try:
    client.wait(sid)
    client.put(sid, "hello.py", b'print("ready")\n')
    result = client.exec(sid, ["python3", "hello.py"])
    print(result["exit_code"], result.get("stdout", ""))
finally:
    client.remove(sid)
    client.wait(sid, "deleted")
```

## TypeScript

在 `sdk/typescript` 目录执行 `npm ci` 和 `npm pack`，然后在应用目录执行 `npm install /path/to/basalt-0.1.0.tgz`。私有 CA 可在启动 Node.js 前通过 `NODE_EXTRA_CA_CERTS` 指定。

```ts
import { Client } from "basalt";

const client = new Client(process.env.BASALT_SERVER!, process.env.BASALT_TOKEN!);
const { id } = await client.create({ driver: "microvm", storage: "nfs", kind: "session" });
try {
  await client.wait(id);
  await client.put(id, "hello.py", new TextEncoder().encode('print("ready")\n'));
  const result = await client.exec(id, ["python3", "hello.py"]);
  console.log(result.exit_code, result.stdout);
} finally {
  await client.remove(id);
  await client.wait(id, "deleted");
}
```

两个 SDK 均支持 `list`、`get`、`wait`、`start`、`stop`、`remove`、`claim` 和 `release`。工作区二进制读写使用相对路径和 `bytes` 或 `Uint8Array`。每页最多列出 100 个任务，可传入上页末条任务的 ID 继续查询。使用预热模板时，以 `claim` 创建会话，再调用 `wait` 和 `release`。创建和认领支持调用方提供幂等键，重试同一请求时应复用原键。

`install` 调用管理端的软件包安装接口，需要在创建 microVM 时启用 `writable_root` 与 `allow_package_install`。普通命令以参数数组传给 `exec`。命令退出码、超时和输出截断状态见响应。控制面报告执行结果未知时，`APIError.outcome_unknown`（Python）或 `APIError.outcomeUnknown`（TypeScript）为真。SDK 对有副作用的工具调用只发送一次请求。

两个 SDK 都提供 `fork` 和 `merge`，Fork 的幂等键用于关联同一批子沙箱。Python 通过 `workspace_save`、`workspace_sync` 和 `exec_stream` 操作工作区与输出流。TypeScript 对应 `workspaceSave`、`workspaceSync` 和 `execStream`。输出回调收到通道名称和字节，最终结果含退出码。提前断开的命令流按执行结果未知处理。默认请求超时为 660 秒，可通过 Python 构造参数 `timeout`（秒）或 TypeScript 构造参数 `timeoutMs`（毫秒）调整。

Python 的 `exec` 和 `exec_stream` 接受 `env=["LANG=C"]`、`working_dir="/workspace"` 和 `timeout_seconds`。TypeScript 的两个执行方法支持 `{ env: ["LANG=C"], workingDir: "/workspace", timeoutSeconds: 30 }`，也兼容原先的数字超时参数。

| 操作 | Python | TypeScript |
| --- | --- | --- |
| 连接本地 Unix 套接字守护进程 | `Client.local(socket_path=...)` | `Client.local({ socketPath })` |
| 直接运行代码片段（python/node/bash） | `run_code` | `runCode` |
| 暂停与恢复（支持磁盘回退） | `pause`、`resume(sid, allow_disk_fallback=...)` | `pause`、`resume(id, allowDiskFallback?)` |
| 创建/列举检查点与回退 | `checkpoint`、`list_checkpoints`、`rewind` | `checkpoint`、`listCheckpoints`、`rewind` |
| 从检查点或内存态分叉 | `fork(sid, count, from_checkpoint=..., mode=...)` | `fork(id, count, key, { fromCheckpoint, mode })` |
| 查询租户用量计量 | `usage` | `usage` |
| 读取工作区目录页 | `workspace_tree` | `workspaceTree` |
| 读取执行记录列表和单条记录 | `execution_logs`、`execution_log` | `executionLogs`、`executionLog` |
| 列出可见工作节点 | `list_nodes` | `listNodes` |
| 认领并读取来源 | `claim_with_info` | `claimWithInfo` |
| 启动与列出后台进程 | `start_process`、`list_processes` | `startProcess`、`listProcesses` |
| 发送信号与调整终端尺寸 | `signal_process`、`resize_pty` | `signalProcess`、`resizePty` |
| 从字节偏移读取或连接终端 | `process_output`、`attach_process` | `processOutput`、`attachProcess` |
| 获取浏览器预览入口 | `preview_url` | `previewUrl` |

目录页和日志页的 `next` 可作为下一页的 `cursor`。认领结果包含 `task` 和 `source`，支持该响应头的控制器返回 `warm` 或 `cold`。错误响应附带的 `Retry-After` 保存在 Python 的 `APIError.retry_after` 或 TypeScript 的 `APIError.retryAfter` 中。

## 断线后继续使用同一个终端

在运行中的 Linux 用户命名空间容器或 Firecracker 会话中，先保存启动返回的 `process_id`。每次读取的 `next` 是下一次连接的起始字节位置。客户端退出后，可以凭同一个句柄和偏移从另一客户端接续。启动请求的响应丢失时可先列举进程，再决定如何恢复。

```python
proc = client.start_process(sid, ["/bin/sh"], pty=True, rows=24, cols=80)
pid = proc["process_id"]
with client.attach_process(sid, pid) as term:
    term.write(b"printf 'ready\\n'\n")
    page = term.read()
    offset = page["next"]

client.resize_pty(sid, pid, 32, 100)
with client.attach_process(sid, pid, offset=offset) as term:
    term.write(b"exit 7\n")
    while True:
        page = term.read()
        for frame in page["frames"]:
            print(frame["data"].decode(errors="replace"), end="")
        if page["state"] == "exited" and page["next"] == page["end"]:
            break
```

交互终端合并输出到 `pty` 通道。普通进程分别保留 `stdout` 和 `stderr`。进程管理器保留有界历史，旧偏移被淘汰时，响应中的 `truncated` 和 `earliest` 标明可继续读取的位置。停止或释放会话会回收进程。MCP 对具备该能力的会话提供 `start_process`、`stop_process`、`read_process_output`。[HTTP、WebSocket 与进程帧](../docs/openapi.yaml)

运行 Web 服务时，将端口加入策略的 `allow_preview_ports`，让服务监听同一个会话的 loopback，再通过 `client.preview_url(sid, port)` 或 `await client.previewUrl(sid, port)` 取得入口。在浏览器里打开该入口后，在控制面完成登录，页面和子资源会从该沙箱端口的专属域加载。[配置预览域与端口](../sandbox/POLICY.md)

## Browser-Use 与 RL Rollout 辅助模块

两个 SDK 均提供面向浏览器代理与 RL 批量 Rollout 的端到端封装（与 `Client` 完全集成并通过单元测试验证）：

- **Browser-Use（Python & TypeScript）**：`BrowserSession(client, sandbox_id, cdp_port=9222, novnc_port=6080)` 底层调用 `client.preview(sandbox_id, port)`，提供 CDP 连接信息与 noVNC 实时画面链接：
  - Python：`cdp_endpoints()`、`cdp_url()`、`cdp_ws_url()`、`connect_options(token=...)`、`live_view_url()`
  - TypeScript：`cdpEndpoints()`、`cdpConnectOptions(token?)`、`liveViewUrl()`
- **RL Rollout（Python & TypeScript）**：
  - Python：`publish_checkpoint(client, checkpoint_id)`、`clone_checkpoint(client, checkpoint_id, count, ttl_seconds=300)` 与上下文管理器 `RolloutPool`（`status()`、`exec_batch(args=..., commands=...)`、`destroy()`）
  - TypeScript：`publishCheckpoint(client, checkpointId)`、`cloneCheckpoint(client, checkpointId, count, ttlSeconds?)` 与 `RolloutPool`（`status()`、`execBatch(...)`、`destroy()`）

> 桌面/移动端 GUI 助手（`basalt.gui` / `sdk/typescript/src/gui.ts`）属于实验态模块，不从 GA 顶层包导出。

## 端到端验证

配置上述地址和令牌，并将 `BASALT_TEST_SPEC` 设为该测试集群可以调度的会话 JSON（关闭软件包安装授权）。可选的 `BASALT_TEST_TEMPLATE` 用于验证预热认领。以下脚本在控制面创建自己的测试会话，验证执行结果和停机恢复，随后回收会话。

```sh
PYTHONPATH=sdk/python python3 sdk/tests/roundtrip.py
npm --prefix sdk/typescript run build
node sdk/tests/roundtrip.mjs sdk/typescript/dist/index.js
```

可用后端、工作区和策略配置见[集群与沙箱使用说明](../sandbox/README.md)。
