# basalt 容器与沙箱统一架构设计

- 日期：2026-11-30
- 状态：Phase 1 至 Phase 5 已实施
- 范围：将根模块 `basalt`（容器运行时）与 `sandbox` 子模块（Agent 沙箱与集群）整合为统一多后端运行时平台

---

## 1. 背景与目标

### 1.1 合并前的基线

合并前，容器运行时和沙箱分别使用以下两个产品模块。Go CI 示例另有用于离线构建的独立模块。

| 项目 | 模块 | Go 版本 | 主要能力 |
| --- | --- | --- | --- |
| 容器运行时 | `github.com/hejw/basalt` | 1.22 | Linux namespaces、overlayfs、cgroup v2、bridge/veth/NAT、OCI 镜像拉取与分层存储、Volume、CI Pipeline、嵌套运行 |
| Agent 沙箱 | `github.com/hejw/basalt/sandbox` | 1.25 | Firecracker microVM、Linux bubblewrap 原生沙箱、macOS Seatbelt、防 SSRF 出口代理（`egress`）、有界工具 RPC 与 MCP、三路合并工作区同步（`workspace` + `snapshot`）、PostgreSQL 多节点集群（`cluster`） |

### 1.2 割裂带来的问题

- **基础能力重复**：随机 ID 生成、原子 JSON 落盘、flock、安全文件读写、有界进程执行等在两侧各写一遍。
- **隔离能力割裂**：容器引擎缺少 rootless userns、seccomp、cap-drop 和出口代理；沙箱的 Linux 原生后端却依赖外部 `bwrap`，没有 cgroup 配额，也不支持 OCI 镜像。
- **镜像不通**：沙箱的 Firecracker 只能使用预构建 ext4 模板，无法直接使用容器侧已有的 OCI 镜像存储。
- **调度单一**：集群只能调度 Firecracker，没有 KVM 的 Linux 节点无法参与。
- **入口分裂**：`basalt` 与 `basalt-sandbox` 两个 CLI 各自维护平台守卫与命令树。

### 1.3 已对齐的四项架构原则

1. **统一多后端运行时平台**：底层抽象多种隔离驱动（容器 / microVM / Native），共享镜像与基础库，上层同时服务容器 CLI、CI Pipeline 与 Agent 沙箱/集群。
2. **单一 Go Module + 多角色二进制**：合并为单一 Go 1.25 Module，按角色构建少量二进制：`basalt` 主程序、`basalt-guest`、`basalt-proxy`。
3. **四项跨界能力打通**：OCI 镜像直通沙箱、自研容器引擎替代 Linux bubblewrap、安全与基础能力双向复用、Cluster 控制面多后端化。
4. **分阶段演进**：先落地底座合并与统一抽象，再逐阶段推进，每个阶段独立可编译、可测试、可交付。

---

## 2. 五层目标架构

```mermaid
flowchart TB
    subgraph L5["L5 接入与控制面层"]
        CLI["cmd/basalt 统一 Cobra 入口"]
        MCP["internal/tools MCP 服务"]
        Cluster["internal/cluster 多后端调度"]
    end

    subgraph L4["L4 编排与高阶能力层"]
        Pipeline["internal/pipeline CI 引擎"]
        Workspace["internal/workspace 与 internal/snapshot"]
        RPC["internal/rpc 有界工具协议"]
    end

    subgraph L3["L3 统一隔离驱动层 internal/driver"]
        IF["driver.Backend 统一接口"]
        D1["driver/container 容器驱动"]
        D2["driver/microvm Firecracker 驱动"]
        D3["driver/native macOS Seatbelt 驱动"]
    end

    subgraph L2["L2 镜像存储与安全网络底座"]
        OCI["internal/auth registry image"]
        Net["internal/network 与 internal/egress"]
        Vol["internal/volume cgroups state"]
    end

    subgraph L1["L1 通用基础设施层 internal/core"]
        Core["storage id taskstate safefs filetree process keylock netutil"]
    end

    L5 --> L4
    L4 --> L3
    L3 --> L2
    L2 --> L1
    L4 --> L1
```

### 2.1 各层职责

| 层 | 目录 | 职责 | 约束 |
| --- | --- | --- | --- |
| L1 公共基座 | `internal/core/*` | 原子 JSON/flock、统一 ID、生命周期状态常量、`os.Root` 安全文件 I/O、确定性 tar.gz 与目录原子交换、有界进程执行、per-key 锁、Unix socket 工具 | 仅标准库与 `golang.org/x/sys`，零重依赖，guest/proxy 可直接复用 |
| L2 底座 | `internal/{auth,registry,image,network,egress,volume,cgroups,state}` | OCI 拉取与分层存储、网络模型（none/egress/bridge）、防 SSRF 代理、卷、cgroup v2、实例状态持久化 | 不感知上层编排 |
| L3 驱动 | `internal/driver/*` | 以 `Backend` 接口封装容器、microVM、Native 三种隔离技术，通过 `Capabilities` 声明差异 | 上层只依赖接口 |
| L4 编排 | `internal/{pipeline,workspace,snapshot,rpc}` | CI 阶段编排、三路合并工作区同步、有界 exec/read/write/workspace_* 协议 | 基于 `driver.Backend` |
| L5 接入 | `cmd/*`、`internal/{cli,tools,cluster}` | 统一 CLI、MCP（stdio / Streamable HTTP）、多节点控制面与 Worker | 面向用户与外部系统 |

---

## 3. 统一后的仓库结构

### 3.1 目标目录树

```text
basalt/
├── go.mod                          # 唯一产品模块 github.com/hejw/basalt (go 1.25.0)
├── Makefile                        # 统一构建与发布入口
├── cmd/
│   ├── basalt/                 # 统一主二进制
│   ├── basalt-guest/           # Firecracker 客机代理（零重依赖）
│   └── basalt-proxy/           # netns 出口代理垫片（零重依赖）
├── internal/
│   ├── cli/                        # 原根 cmd/ 迁入，按命令组注册
│   ├── driver/                     # Phase 2 起：Backend 接口与三驱动
│   │   ├── container/
│   │   ├── microvm/
│   │   └── native/
│   ├── image/                      # OCI 分层存储，Phase 4 增加 ext4 物化器
│   ├── registry/
│   ├── auth/
│   ├── cgroups/
│   ├── network/
│   ├── egress/
│   ├── volume/
│   ├── state/
│   ├── pipeline/
│   ├── workspace/
│   ├── snapshot/
│   ├── rpc/
│   ├── tools/
│   ├── cluster/
│   └── core/
│       ├── storage/
│       ├── id/
│       ├── taskstate/
│       ├── safefs/
│       ├── filetree/
│       ├── process/
│       ├── keylock/
│       └── netutil/
└── tests/                          # 集成、E2E 与依赖边界门禁
```

### 3.2 现有目录到目标目录的映射

| 当前位置 | 目标位置 | 说明 |
| --- | --- | --- |
| `go.mod`（Go 1.22）+ `sandbox/go.mod`（Go 1.25） | 根 `go.mod`（Go 1.25） | 合并依赖，统一 `golang.org/x/sys`；删除 `sandbox/go.mod` 与 `sandbox/go.sum` |
| `cmd/*.go` | `internal/cli/` | 释放 `cmd/` 给多二进制布局 |
| `main.go` | `cmd/basalt/main.go` | 两个入口共用 `cli.Main`，先分发 `__init` 与 `_supervise`，保留根目录构建方式 |
| `cmd/root_other.go` | `internal/cli/root_other.go` | 一刀切拦截改为按命令注解控制 |
| `sandbox/cmd/basalt-guest` | `cmd/basalt-guest` | 保持零重依赖 |
| `sandbox/cmd/basalt-proxy` | `cmd/basalt-proxy` | 保持零重依赖 |
| `sandbox/cmd/basalt-sandbox` | `cmd/basalt` | 管理命令与 MCP 归入 `basalt sandbox` |
| `internal/storage` | `internal/core/storage` | 统一原子 JSON、flock、路径约定 |
| `sandbox/internal/taskid` | `internal/core/id` | 实例默认生成 24 位 hex，Pipeline 生成 12 位。已有容器 ID 由状态存储读取 |
| `sandbox/internal/taskstate` | `internal/core/taskstate` | |
| `sandbox/internal/safefs` | `internal/core/safefs` | |
| `sandbox/internal/filetree` | `internal/core/filetree` | |
| `sandbox/internal/process` | `internal/core/process` | |
| `sandbox/internal/keylock` | `internal/core/keylock` | |
| `sandbox/internal/netutil` | `internal/core/netutil` | |
| `sandbox/internal/egress` | `internal/egress` | |
| `sandbox/internal/snapshot` | `internal/snapshot` | |
| `sandbox/internal/workspace` | `internal/workspace` | |
| `sandbox/internal/rpc` | `internal/rpc` | |
| `sandbox/internal/tools` | `internal/tools` | |
| `sandbox/internal/cluster` | `internal/cluster` | Phase 5 多后端化 |
| `sandbox/internal/native` | `internal/sandbox/native` | Phase 2 演进为 `internal/driver/native` |
| `sandbox/internal/host` | `internal/sandbox/microvm` | Phase 2 演进为 `internal/driver/microvm` |

---

## 4. 四大核心跨界能力设计

### 4.1 统一隔离驱动抽象（Phase 2）

以工作负载模式与能力矩阵解耦上层编排与底层隔离技术，不强行抹平容器与 microVM 的差异。

```go
package driver

type Mode string

const (
    ModeService Mode = "service" // 容器：以 Entrypoint/Cmd 为 PID 1，支持日志与端口发布
    ModeSession Mode = "session" // 沙箱：长生命周期工作区，提供有界 RPC 与 MCP
    ModeJob     Mode = "job"     // 作业：有界执行单条命令，记录结果后回收
)

type NetworkPolicy string

const (
    NetNone   NetworkPolicy = "none"
    NetEgress NetworkPolicy = "egress" // 仅经防 SSRF HTTP(S) 代理访问公网
    NetBridge NetworkPolicy = "bridge" // veth + NAT + 端口发布，容器专属
)

type Capabilities struct {
    SupportsOCIImages   bool
    SupportsPortPublish bool
    SupportsRootless    bool
    SupportsColdMigrate bool
    SupportsPrivileged  bool
    KernelIsolation     bool
}

type Spec struct {
    ID         string
    Name       string
    Driver     string // container | microvm | native，空值表示自动选择
    Mode       Mode
    Image      string // OCI 镜像引用，与 Template 互斥
    Template   string // 离线模板或 Bundle 标识
    Args       []string
    Env        []string
    WorkingDir string
    CPUs       float64
    MemoryMiB  int
    DiskGiB    int
    Network    NetworkPolicy
    Ports      []network.PortMapping
    Mounts     []volume.Mount
    Storage    string         // 远程或快照存储 profile
    Workspace  *workspace.Ref // 共享项目三路同步绑定
    Privileged bool
    Rootless   bool
    TimeoutSec int
}

type Backend interface {
    Name() string
    Capabilities() Capabilities
    Doctor(ctx context.Context) error
    Create(ctx context.Context, spec Spec) (Instance, error)
    Start(ctx context.Context, id string) error
    Stop(ctx context.Context, id string) error
    Remove(ctx context.Context, id string, force bool) error
    Inspect(ctx context.Context, id string) (Instance, error)
    List(ctx context.Context) ([]Instance, error)
    Call(ctx context.Context, id string, req rpc.Request) (rpc.Result, error)
}
```

三驱动能力对比：

| 能力 | container | microvm | native |
| --- | --- | --- | --- |
| 平台 | Linux | Linux + KVM | macOS（Seatbelt） |
| 支持 OCI 镜像 | 是 | 是（Phase 4） | 否 |
| 端口发布 | 是 | 否 | 否 |
| Rootless | 是（Phase 3） | 否 | 是 |
| 冷迁移 | 可选（快照） | 是 | 是（Dir/S3） |
| Privileged | 是 | 否 | 否 |
| 内核级隔离 | 否 | 是 | 否 |
| 支持的模式 | service / session / job | session / job | session / job |

Phase 2 切换 Pipeline 前，作业契约需覆盖等待结束、退出码、实时日志和阶段间共享工作目录。用现有容器 Pipeline 对照验收这四项行为。

### 4.2 自研容器引擎替代 Linux bubblewrap（Phase 3）

`internal/driver/container/isolation` 实现 Linux 进程沙箱。统一 CLI 和原有 `native` 入口共用这套实现。验收覆盖原有离线运行时、cgroup v2 配额、进程回收和 OCI 镜像。

| 原 bwrap 能力 | 自研 driver/container 实现 |
| --- | --- |
| `--unshare-user --uid 1000 --gid 1000 --disable-userns` | 建立 user namespace，将 UID/GID 映射到 1000。分别实现并验证禁止嵌套 user namespace 及 exec 时的 `no_new_privs` |
| `--cap-drop ALL` | 在 init 阶段 `exec` 前清空 Effective、Permitted、Inheritable、Ambient 能力集并丢弃 bounding set |
| `--seccomp 3` | `internal/driver/container/isolation/seccomp_linux.go` 过滤系统调用架构、`io_uring_setup` 和 socket 族 |
| `--ro-bind /usr /etc`、`--remount-ro /`、`--bind workspace/home/tmp` | 支持 OverlayFS（OCI 镜像）与 ReadOnlyBind（离线 Bundle）两种 rootfs 形态，统一 `pivot_root` |
| `--unshare-net` + Unix socket 代理 + `basalt-proxy` | 接入统一 `network.ModeEgress`：宿主启动 `internal/egress` 代理，只读 bind 进容器，由 `basalt-proxy` 暴露容器内 `127.0.0.1:3128` |

### 4.3 Linux 容器和 microVM 使用 OCI 镜像（Phase 4）

```mermaid
flowchart LR
    Ref["--image 镜像引用"] --> Pull["registry 与 image 内容寻址层存储"]
    Pull --> C["driver/container 直接 overlayfs 挂载"]
    Pull --> VM["image/ext4 物化器"]
    VM --> Inject["组合可信 guest 启动环境、工作负载 rootfs 与 /workspace"]
    Inject --> Build["Go ext4 写入器生成只读工作负载盘"]
    Build --> Cache["内容寻址缓存 vm-images"]
    Cache --> FC["Firecracker 从可信模板启动并挂载只读工作负载盘"]
```

- OCI 层存储（`layers/sha256/<diffID>`）同时供给容器 overlayfs 与 microVM 根盘构建。物化时须还原层中的删除标记、目录遮蔽、文件所有者及权限。
- microVM 使用可信 guest 启动环境加载镜像中的工作负载。稀疏 ext4 缓存键包含镜像摘要、目标架构与 guest 启动环境版本。
- 容器与 microVM 共享同一套镜像 `Env`、`WorkingDir`、`Entrypoint`、`Cmd` 合并语义。
- 离线场景零退化：Firecracker 预构建 `development.ext4` 模板与 macOS 离线包继续作为显式模板来源保留。

### 4.4 Cluster 多后端调度与 Pipeline 收口（Phase 5）

- `cluster.Spec` 新增 `Driver`（默认 `microvm` 保持向后兼容，可选 `container`、`native`）与 `Image`（OCI 引用）。
- `cluster.Report` 由单一 `runtime: firecracker` 演进为 `Drivers` 列表，每个驱动上报各自支持的架构、存储 profile、模板与 OCI 能力。
- `store.place` 按 `spec.Driver` 匹配节点：
  - `microvm`：校验 `kernel_sha256`、`template_version` 与远程存储 profile；
  - `container` 与 `native`：按架构、存储 profile 和运行时模板版本匹配，普通 Linux 节点可承接容器任务，macOS 节点可承接 Seatbelt 任务。
- 无 KVM 的 Linux Worker 因此可以纳管容器沙箱、短作业与 CI Pipeline 阶段。
- Worker 启动探测、心跳、数据库放置查询及命令执行按驱动选择。放置和清理均检查 Worker 协议版本与能力，使用当前协议的节点才能承接相应任务。
- 补充：Cluster 现有的幂等、`outcome_unknown` 不重放、租户公平调度与 mTLS 语义保持不变。

---

## 5. 关键工程约束与兼容策略

### 5.1 CLI 统一入口

- 统一主入口为 `basalt`：原容器命令（`run`、`ps`、`inspect`、`logs`、`stop`、`rm`、`exec`、`pull`、`images`、`rmi`、`image`、`login`、`logout`、`volume`、`pipeline`）保持完全兼容。
- 沙箱与集群命令归入 `basalt sandbox ...`、`basalt server`、`basalt worker`。
- 过渡期已结束。管理、集群和 MCP 使用 `cmd/basalt`，Linux 客机与出口代理分别使用 `cmd/basalt-guest` 和 `cmd/basalt-proxy`。

### 5.2 guest 与 proxy 的零重依赖红线

`cmd/basalt-guest`（放进 Firecracker ext4 根盘）与 `cmd/basalt-proxy`（放进容器/沙箱网络命名空间）必须保持精简，禁止间接依赖：

- `github.com/aws/aws-sdk-go-v2`
- `github.com/lib/pq`
- `github.com/spf13/cobra`
- `github.com/google/go-containerregistry`
- `github.com/modelcontextprotocol/go-sdk`
- `github.com/Microsoft/hcsshim`

`tests/depguard_test.go` 用 `go list -deps` 检查 Linux 的 guest 和 proxy，并在 Linux 与 macOS 上检查 `internal/core/...` 的依赖。两组检查均覆盖 amd64 和 arm64。

### 5.3 平台守卫精细化

合并前的 `cmd/root_other.go` 在非 Linux 平台统一拦截子命令。Phase 1 在 `internal/cli/root_other.go` 按命令及其祖先的注解判断。

- 标注 `linux_only` 的命令（`run`、`ps`、`inspect`、`logs`、`stop`、`rm`、`exec`、`volume`）在 macOS 返回 `ErrRequiresLinux`；
- `sandbox`（macOS Seatbelt）、`pipeline`（native 或远程运行）、`worker`（native）、`server`、`pull`、`images`、`rmi`、`image`、`login`、`logout` 可在 macOS 正常运行，镜像使用 `~/Library/Application Support/basalt`；
- 同时补充 `__completeNoDesc` 的放行，并避免子命令定义自己的 `PersistentPreRunE` 遮蔽根守卫。

### 5.4 ID 格式兼容

- 容器旧 ID 为 12 位 hex（6 字节），沙箱与集群 ID 为 24 位 hex（12 字节）。
- 新实例使用 24 位 hex。容器状态沿用单路径段校验，可管理已有 12 位和可读 ID。沙箱任务及工作区修订严格校验 24 位，Pipeline 运行编号保留 12 位。
- 不迁移、不改写已有本地状态目录。

### 5.5 持久化与 Worker 协议

容器状态使用 `config.json`，会话使用 `task.json`。Phase 5 的 Worker 心跳使用协议版本 2。控制面记录每次放置的节点和私有快照清理回执。调度及清理均检查驱动、架构、模板版本、存储与工作负载来源。Firecracker 另需内核摘要匹配。

---

## 6. 五阶段演进路线

| 阶段 | 核心交付 | 风险 | 验收标准 |
| --- | --- | --- | --- |
| Phase 1 | 合并单一 `go.mod`（Go 1.25）、整合 `internal/core/*` 基座、平迁沙箱业务包、建立 `cmd/basalt` 统一 CLI 骨架、guest/proxy 依赖门禁 | 低（纯结构整合，不改运行时语义） | 根目录 `go test ./...` 全绿；macOS 与 Linux arm64/amd64 交叉编译全绿；guest/proxy 门禁通过 |
| Phase 2 | 落地 `internal/driver` 接口，封装 container/microvm/native 三驱动；`pipeline` 改基于 `driver.Backend` | 中 | 三驱动通过统一契约测试；`pipeline run --driver` 可切换后端 |
| Phase 3 | 强化 `driver/container`：rootless userns、seccomp、cap-drop、`ModeEgress`、`ModeSession` RPC/MCP/Workspace，替代 Linux bwrap | 中高 | 无 root Linux 用户可运行容器沙箱并通过原 `native-e2e.py` 隔离用例 |
| Phase 4 | 实现 `internal/image/ext4`（OCI 到稀疏 ext4 缓存），打通 `--image` 到 Firecracker 与容器沙箱 | 中 | `--driver microvm --image alpine:latest` 在 KVM 节点跑通 |
| Phase 5 | `cluster` 控制面与 Worker 多后端化，Pipeline 远程调度 | 中 | `cluster_test.go` 覆盖多驱动调度与隔离；无 KVM Worker 成功承接容器作业 |

---

## 7. Phase 1 详细实施清单（历史计划）

Phase 1 遵循“零行为回归、先合骨架与底座”：不改变容器、Firecracker、macOS Seatbelt 与集群的底层协议和持久化格式，只完成模块统一、包重组、去重与统一 CLI 接入。

### 7.1 模块与构建

1. 根 `go.mod` 升级为 `go 1.25.0`，合入 `sandbox/go.mod` 的直接依赖（`aws-sdk-go-v2`、`aws-sdk-go-v2/service/s3`、`lib/pq`、`mdlayher/vsock`、`modelcontextprotocol/go-sdk`），统一 `golang.org/x/sys`，执行 `go mod tidy`。
2. 删除 `sandbox/go.mod` 与 `sandbox/go.sum`。
3. 新增根 `Makefile`：`build-native`、`build-linux`（产出 `basalt`、`basalt-guest`、`basalt-proxy`、`basalt-sandbox`）、`test`、`vet`、`linux-release`、`macos-release`。
4. 保留 `sandbox/Makefile` 并转发到根 Makefile，同时更新 `sandbox/scripts/*` 中的构建路径引用，保证现有发布流程不断裂。

### 7.2 公共基座整合

1. 将 `internal/storage` 迁入 `internal/core/storage`。microVM 和 native 继续共用 `core/safefs.WriteJSON`，保留 `os.Root`、私有文件权限以及文件和父目录的同步。
2. `sandbox/internal/{taskid,taskstate,safefs,filetree,process,keylock,netutil}` 迁入 `internal/core/{id,taskstate,safefs,filetree,process,keylock,netutil}`。
3. 各处重复的 12 字节 hex ID 生成统一为 `core/id.New()`。

### 7.3 业务包平迁

按 3.2 节映射表迁移 `egress`、`snapshot`、`workspace`、`rpc`、`tools`、`cluster`，并将 `native` 与 `host` 分别迁入 `internal/sandbox/native` 与 `internal/sandbox/microvm`；全部 import 路径改写为 `github.com/hejw/basalt/internal/...`。

### 7.4 二进制入口与 CLI

1. 根 `cmd/*.go` 迁入 `internal/cli/`，按命令组注册。
2. 新建 `cmd/basalt/main.go`：优先拦截 `runtime.IsInitProcess(os.Args)` 与 Linux 下的 `_supervise`（通过平台 helper 解耦），其余交给 `cli.Execute()`。
3. `cmd/basalt-guest`、`cmd/basalt-proxy` 自 `sandbox/cmd/` 迁入。
4. `cmd/basalt-sandbox` 作为过渡兼容入口。
5. 平台守卫按 5.3 节改为命令注解。

### 7.5 依赖门禁测试

新增 `tests/depguard_test.go`，用 `go list -deps ./cmd/basalt-guest ./cmd/basalt-proxy`（`GOOS=linux`）断言不含 5.2 节所列依赖。

### 7.6 验证命令

```sh
go vet ./...
go test ./...
go test -v ./tests -run TestBinaryDependencyBoundaries

CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath ./cmd/...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath ./cmd/...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -o bin/darwin-arm64/basalt ./cmd/basalt
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -o bin/darwin-amd64/basalt ./cmd/basalt

go build -o bin/native/basalt ./cmd/basalt
./bin/native/basalt --help
./bin/native/basalt sandbox --help
./bin/native/basalt server --help
```

macOS 与 Linux ARM64 上的单元测试和发布包 E2E 已通过。两端均验证了新 CLI 配原离线运行时读取旧任务、传递退出码、重启后保留工作区，并通过目录与 S3 快照恢复测试。Linux 另外验证了读取既有 12 位容器 ID、容器 PID 1、Firecracker 启动就绪通知，以及两个 KVM 节点间的冷迁移。amd64 的验收覆盖 macOS 和 Linux 交叉编译及 Linux guest/proxy 依赖检查。

---

## 8. 风险与待确认事项

| 风险 | 缓解 |
| --- | --- |
| 合并后主二进制依赖变重 | guest/proxy 由门禁测试隔离；主二进制仅面向宿主机 |
| 目录迁移破坏现有打包脚本与 E2E | 保留 `sandbox/Makefile` 转发，发行包和 E2E 使用统一主入口 |
| Phase 3 rootless 与 seccomp 在不同内核策略下表现不一 | `doctor` 显式探测并给出错误，使用 `sandbox --driver container doctor` 验证 |
| 容器与 microVM 能力差异被抽象抹平 | 使用 `Capabilities` 显式声明，不支持的组合在 `Create` 前拒绝 |
| 历史 12-hex 容器目录兼容 | `state.Store` 保留原有单路径段校验和状态目录布局 |

## 9. 实施结果与验收入口

| 阶段 | 落地及验证 |
| --- | --- |
| 2 | `internal/driver` 定义生命周期、能力、作业 I/O。Pipeline 通过相同作业契约等待退出、记录实时日志、传递阶段工作区。三驱动公用 `tests/driver-contract.py`。 |
| 3 | Linux 容器沙箱使用内核 namespace、只读挂载、seccomp、能力清空、委派 cgroup v2 和过滤代理。离线发行包由 `sandbox/tests/native-e2e.py` 验证。 |
| 4 | OCI 层合并处理 whiteout 与 opaque 目录。宿主用 Go ext4 写入器生成内容寻址的只读工作负载盘，原始 UID、GID、权限进入盘内元数据。可信系统盘继续承载 guest 与可写工作区。 |
| 5 | 控制面按驱动和镜像来源调度会话、短作业和 Pipeline 阶段。`internal/cluster/placement_drivers_test.go` 覆盖节点匹配。`sandbox/tests/cluster-lima.py` 通过 `--container-node`、`--image-cache`、`--guest-bin` 和 `--native-bundle` 接入四个 Worker 验证远程执行。 |

arm64 联合验收使用两台 KVM 节点、一台无 KVM 的 Debian 节点和一台 macOS Seatbelt Worker。三种驱动都通过本地契约测试和远程多阶段 Pipeline 测试。容器和 Firecracker 均实际运行 `alpine:latest`，读取到 Alpine 3.24.4。两台 KVM 节点完成冷迁移并验证工作区恢复。Debian 普通用户在委派的 cgroup 中执行任务，实测 64 MiB 内存和 0.5 CPU 配额生效，任务删除后 cgroup 已回收。

macOS 与 Linux 的 arm64 离线发行包均通过 MCP、超时、出口代理、目录与 S3 快照恢复验收。amd64 完成两种操作系统的交叉编译及 Linux 发行包构建。原有 Linux 常驻容器的 bridge 端口发布、后台启停、失败回滚和默认 Pipeline 也通过回归测试。
