# 沙箱策略与宿主凭据

把策略随项目提交，在本地沙箱、Pipeline 和集群使用同一份字段。CLI 接受单个 JSON 或 YAML 文档，版本为 1，最大 64 KiB。未知字段会使加载失败。

```yaml
version: 1
network: egress
allow_domains: [api.github.com]
secrets: [GITHUB_TOKEN]
timeout_seconds: 45
max_output_bytes: 16384
```

```sh
basalt sandbox --driver native run --policy policy.yaml -- sh -c \
  'curl --fail --silent -H "Authorization: Bearer $GITHUB_TOKEN" https://api.github.com/user'
basalt pipeline run --driver container --policy policy.yaml ci.yaml
```

Pipeline 顶层的 `policy: policies/build.yaml` 相对 Pipeline 文件解析，也可加 `--policy` 进一步收紧限制。集群客户端在 sandbox 或 stage 请求中传入 `policy` 对象，控制服务配置中的 `policy_ceiling` 给所有请求施加上限。服务端按令牌身份选择 Worker，含策略的请求要求 Worker 声明策略支持。`sandbox inspect ID` 可查看生效的 `spec.policy`、`spec.policy_digest` 和实际隔离方式。跨节点恢复受策略保护的进程沙箱时，在 `start --storage PROFILE --policy policy.yaml ID` 提供匹配的策略。

| 字段 | 作用与支持范围 |
| --- | --- |
| `network`、`allow_domains` | 默认断网。`egress` 通过宿主代理访问 HTTP 80 或 HTTPS 443。域名列表只接受精确 DNS 名，空列表拒绝所有域名，省略列表沿用代理对公网的过滤。显式列出域名会启用 egress。 |
| `secrets` | 宿主授权目录中的引用名，同时作为沙箱内的环境变量名。需要 egress 和非空域名列表。配置 `policy_ceiling` 后，只有上限中显式列出的引用可用。省略 `secrets` 和空列表都会禁止引用凭据。 |
| `allow_preview_ports` | 允许通过浏览器预览的会话 TCP 端口，例如 `[3000, 8080]`。默认禁用。配置集群上限时取交集。端口 3128 由出口代理使用。 |
| `deny_read` | 沙箱内的绝对路径，目录规则覆盖其子树。Linux 用户命名空间和微虚拟机在每次执行前遮蔽目标，目标须存在且路径不能经过符号链接。可写挂载下只接受挂载根或其直接子项，保护目录会覆盖整棵子树。策略也必须保留 `/dev/null` 和 `/proc/self/fd`。文件工具也检查请求路径及打开后的实际路径。 |
| `cpus`、`memory_mib`、`pids_max` | Linux 容器使用 cgroup v2 和已委派的控制器。微虚拟机使用整核 vCPU、VM 内存和 guest pids cgroup。Seatbelt 收到这些硬限制时拒绝创建。 |
| `disk_gib` | Firecracker 限制可写系统盘大小。Linux 容器需要启用项目配额的 XFS、配额权限和任务自有工作区，外部共享缓存只能只读挂载。Seatbelt 拒绝硬磁盘上限。 |
| `timeout_seconds`、`max_output_bytes` | 每次命令的时间和每个输出流的字节上限，分别最多 600 秒和 65,536 字节。未指定时使用原有默认值。 |
| `allow_landlock` | 允许 Linux 用户命名空间叠加 Landlock；用户命名空间不可用时允许离线进程模式。 |

### 经典 Linux 服务

常驻容器通过 `basalt run --image IMAGE --policy FILE -d -- COMMAND` 加载策略。`-e NAME=value` 为主进程和之后的 `basalt exec` 设置环境。CPU、内存和 PID 上限应用于同一 cgroup，`deny_read` 掩码保留在容器挂载命名空间。经典服务的根目录可写，涉及可替换祖先的读取掩码会在创建时报告错误。

策略选择 `none` 或 `egress`。受控出口仅在容器回环地址上监听 3128，随容器终止；凭据占位符和公有 CA 同时可用于主进程和 exec。显式 bridge、特权模式、发布宿主端口以及经典服务无法执行的 `disk_gib`、`timeout_seconds` 和 `max_output_bytes` 均会报错。

### 部署浏览器预览

以下例子使用 `api.example.com` 提供控制面，`*.apps.example.net` 提供应用页面。将通配 DNS 通过 CNAME 或 A/AAAA 指向 HTTPS 入口。在同一监听器上终止 TLS 时，`tls.cert` 的证书须覆盖 `api.example.com` 和 `*.apps.example.net`。下面的 `preview` 是集群控制面配置的一部分。

```json
{
  "preview": {
    "control_origin": "https://api.example.com",
    "domain": "apps.example.net",
    "signing_key_file": "/etc/basalt/preview.key"
  }
}
```

用 `(umask 077 && openssl rand -out /etc/basalt/preview.key 32)` 创建签名密钥。控制面应使用同一把密钥；更换密钥会撤销已签发的预览凭证。部署身份网关时，将登录 Cookie 限定在控制面主机，原样保留经验证的原始 Host，并通过已配置的 mTLS 连接向控制面转发身份。示例将控制面和预览内容放在不同的可注册域下。

在会话策略中配置 `allow_preview_ports`，运行应用并监听沙箱的 `127.0.0.1`。从具有执行权限的账号调用 `POST /v1/sandboxes/{id}/preview/{port}`，浏览器打开响应中的 `url`。仅使用 Bearer 的部署在控制面页面输入令牌；可信身份网关使用现有身份。交换票据有效期 60 秒，并绑定发起请求的浏览器，成功后签发有效期十分钟的目标域专有 HttpOnly Cookie。每个沙箱端口的预览页面与子资源使用独立 HTTPS 来源。

控制面按租户和归属人限速，每次请求检查实例状态与允许端口。停止实例、释放认领或重新启动后，旧授权失效。应用的请求头中剥离控制面认证和身份信息，应用返回的 Cookie 限定在自身主机。预览使用 Linux 用户命名空间容器后端或安装了预览 Guest agent 的 Firecracker 模板。

```sh
# 使用当前会话的 ID。CLI 从 BASALT_TOKEN 读取控制面凭据。
basalt sandbox --server https://api.example.com preview "$SANDBOX_ID" 3000
```

管理员可使用 `python3 sandbox/tests/service-policy.py ./basalt` 在配置好委派 UID/GID 和 cgroup v2 的 Linux 验收节点检查经典容器主进程与 exec。控制面的浏览器测试使用 `BASALT_PREVIEW_BROWSER=python3 go test ./internal/cluster -run TestPreviewChromium -count=1`，需要 Playwright 和 Chromium。

### 配置凭据

在实际运行任务的 Worker 或本机管理进程上设置 `BASALT_CREDENTIALS`，值为宿主授权目录文件的绝对路径。授权目录和它引用的值文件都须为私有普通文件，例如权限 `0600`。真实值留在 Worker 上，随任务传输的是引用名、规则和公有 CA 证书。

```json
[
  {
    "tenant": "local",
    "owner": "uid-501",
    "name": "GITHUB_TOKEN",
    "host": "api.github.com",
    "header": "Authorization",
    "scheme": "bearer",
    "file": "/opt/basalt/credentials/github-token"
  }
]
```

本地将示例中的 501 换成运行 CLI 的用户 UID；通过 sudo 创建微虚拟机时使用原操作用户的 UID。集群使用经认证的 tenant 和 owner。对于上例，沙箱中的 `GITHUB_TOKEN` 值为 `BASALT_SECRET_GITHUB_TOKEN`。宿主代理只在匹配的 HTTPS CONNECT 域名、TLS SNI 和内层 HTTP Host 上替换指定请求头中的完整占位符。每个凭据代理单独签发证书并校验上游公共证书。重定向由客户端按新目的地重新发起。

默认使用 `Authorization` 和 `bearer`。Git HTTPS Basic 认证可配置 `scheme: basic`，让客户端以占位符为密码，或以占位符为用户名并留空密码。使用 API 密钥头的服务可配置 `header: X-Api-Key` 和 `scheme: raw`。curl、Git、Python、pip、Node 和 npm 的运行环境会得到任务 CA 路径。使用证书固定或自带 TLS 信任库的客户端需要支持该 CA 才能使用宿主凭据注入。

### 在禁用 userns 的 Linux 运行

```yaml
version: 1
network: none
allow_landlock: true
timeout_seconds: 30
```

```sh
basalt sandbox --driver container doctor
basalt sandbox --driver container run --policy offline.yaml -- python -c 'print("ready")'
```

`doctor` 报告可用的 `userns` 或 `landlock` 模式。降级模式要求普通用户、离线 bundle 和 Landlock ABI 3 或更高版本。ABI 3 提供文件截断限制，ABI 4 可以附加 TCP 规则。该模式共享宿主 PID 和网络命名空间，用 Landlock 限制文件访问，用 seccomp 关闭外部套接字和跨进程操作。ABI 6 起允许域内信号，ABI 9 起允许在可写目录建立并访问域内 Unix socket。较早 ABI 上，组长可接收本任务的定向信号，独立进程组支持组内广播，需要给任意子进程发信号的应用应使用 ABI 6 或更新版本。显式声明每任务进程、CPU 或内存配额需要委派 cgroup。无委派时沿用宿主 UID 原有的进程上限。管理员可用 `BASALT_LANDLOCK_UID_PIDS` 另设该 UID 所有线程共享的预算。任务使用实际工作区路径，脚本可通过相对路径、`HOME`、`TMPDIR` 和 `VIRTUAL_ENV` 定位文件。OCI、网络出口、共享缓存挂载和无法在必需授权目录内落实的 `deny_read` 例外会被拒绝。[Linux Landlock ABI](https://docs.kernel.org/userspace-api/landlock.html)

### 验证运行环境

在 Ubuntu 24.04 ARM64 上，`userns` 和禁用非特权 userns 后的 `landlock` 均通过真实 CLI 的文件读取、宿主回环端口、输出截断和退出码检查。带 XFS 项目配额的容器实际获得 0.5 CPU、256 MiB 内存和 32 个进程的上限。在同一临时磁盘上，未设限的目录能分配 1,100 MiB；设置 1 GiB 上限的工作区能分配 16 MiB，内核拒绝 1,100 MiB 的请求。

`tests/policy-e2e.py` 可针对已解压的运行包重跑文件与网络检查。启用出口的后端还会验证凭据占位符、CA 和 Pipeline 日志。以下为 macOS 调用示例。

```sh
python3 sandbox/tests/policy-e2e.py ./basalt \
  --bundle /path/to/basalt-sandbox-darwin-arm64 \
  --driver native --expect-isolation seatbelt
```
