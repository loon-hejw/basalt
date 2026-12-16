# basalt 设计文档

> 用 Go + Linux 原生内核能力(namespaces / cgroups / overlayfs)实现的迷你 Docker，外加基础流水线(CI)功能。部署在主机上运行，不依赖任何容器引擎。

- 日期：2026-06-10
- 状态：已确认，待实现
- 目标平台：**Linux**（开发机为 macOS，但运行/测试需在 Linux 主机或 Linux 虚拟机）
- 主语言：**Go**（运行时层边界保持清晰，后期可替换为 Rust）

---

## 1. 目标与范围

### 1.1 要做什么

1. **类 Docker 容器运行时**（完整档）：基于 Linux 原生沙箱技术实现真正的进程 / 文件系统 / 网络隔离与资源限制。
2. **镜像管理**：本地 rootfs 导入（阶段一）+ OCI registry v2 拉取（阶段二）。
3. **网络**：bridge 网络 + veth + NAT 外网访问 + 端口映射。
4. **数据卷与状态持久化**：volume 管理、绑定挂载、容器元数据落盘。
5. **基础流水线**：YAML 定义、顺序执行 stage/step、每步跑在容器里、共享工作目录、失败即止。

### 1.2 核心技术决策（已确认）

| 决策点 | 选择 | 理由 |
|--------|------|------|
| 目标平台 | Linux | 真正的容器隔离依赖 Linux 内核特性 |
| 语言 | Go | 业界主流（Docker/runc/containerd），`syscall` 原生支持，re-exec 自举成熟 |
| 自举机制 | **re-exec**（`/proc/self/exe` + `__init`） | 纯 Go 无外部依赖，Docker 走过的成熟路线 |
| 架构形态 | 单一 CLI + 磁盘状态文件（**无常驻 daemon**） | 简单，后期可演进到 daemon |
| user namespace | **默认不开（需 root 运行）** | 聚焦隔离核心，rootless 作为后续增强 |
| 镜像来源 | 先本地 tar 导入，后 registry 拉取 | 技术难点在隔离，registry 是体力活 |
| 流水线 | 基础档 | 顺序执行 + 共享工作目录 |

### 1.3 明确不做（YAGNI / 后续增强）

- 不实现完整 OCI runtime spec（hooks、完整 mount 语义等过度设计）。
- 不做 rootless（userns）—— 默认 root 运行。
- 不做常驻 daemon / socket IPC。
- 流水线不做：artifact 显式传递、并行 job、secret 注入、触发器、缓存、条件执行、历史 UI（这些属于标准/完整档）。
- 不做复杂 IPAM（IP 用顺序分配 + 状态文件记录）。

---

## 2. 整体架构与分层

```
basalt (单一 Go 二进制)
│
├── cmd/         CLI 入口与子命令解析 (run/ps/images/build/pipeline...)
│                + 隐藏的 __init 自举入口
│
├── 运行时层 (runtime)
│   ├── container   容器生命周期:create/start/stop/rm/list
│   ├── namespace   re-exec 自举,Cloneflags 设置 (PID/MNT/UTS/NET/IPC)
│   ├── cgroups     资源限制 (CPU/内存),写 cgroup v2 文件
│   ├── rootfs      pivot_root,挂载 /proc /sys /dev
│   └── init        在新 namespace 内执行的初始化逻辑 (__init 入口落点)
│
├── 镜像层 (image)
│   ├── store       镜像/层存储管理
│   ├── overlay     overlayfs 联合挂载 (lower/upper/work/merged)
│   ├── import      本地 rootfs tar 导入       [阶段一]
│   └── registry    OCI registry v2 拉取        [阶段二]
│
├── 网络层 (network)
│   ├── bridge      创建/维护 basalt0 网桥
│   ├── veth        veth pair,一端入容器 netns
│   └── port        端口映射 (iptables DNAT)
│
├── 卷与状态 (storage/state)
│   ├── volume      数据卷管理与挂载
│   └── state       元数据持久化到 /var/lib/basalt/ (JSON 文件)
│
└── 流水线层 (pipeline)
    ├── parser      YAML 解析 (stage/step 定义)
    └── executor    顺序调度,每步调用运行时层跑容器
```

### 2.1 依赖关系（单向）

```
pipeline → runtime → (image + network + storage)
```

- 流水线是运行时的消费者，运行时不感知流水线。
- 镜像 / 网络 / 存储互相独立，都被运行时编排。
- 流水线层只调用 runtime 的公开接口（create/start/wait/rm），不碰底层 namespace/cgroup。

### 2.2 状态目录布局

```
/var/lib/basalt/
├── containers/<id>/
│   ├── config.json     容器配置与运行状态
│   ├── upper/          overlayfs 可写层
│   ├── work/           overlayfs workdir
│   ├── merged/         联合挂载点(容器 rootfs)
│   ├── stdout.log
│   └── stderr.log
├── images/<name>/<tag>/
│   ├── layer/          rootfs 层(阶段一单层;阶段二多层)
│   └── manifest.json   镜像元数据
├── volumes/<name>/     数据卷
├── network/            网桥与 IP 分配记录
└── pipelines/<run-id>/
    ├── workspace/      stage 间共享的工作目录
    └── run.json        流水线运行状态与每 step 日志索引
```

---

## 3. 容器运行时核心（re-exec 自举）

整个项目最核心的机制。以 `basalt run --memory 256m alpine /bin/sh` 为例：

```
1. cmd 层解析参数,生成容器 config,分配容器 ID
2. 准备 rootfs:image 层用 overlayfs 挂载出 merged 目录
3. 父进程 fork 自身:
     cmd = exec.Command("/proc/self/exe", "__init")
     cmd.SysProcAttr = &SysProcAttr{
         Cloneflags: CLONE_NEWUTS | CLONE_NEWPID | CLONE_NEWNS |
                     CLONE_NEWNET | CLONE_NEWIPC,
     }
     // 通过管道把容器 config 传给子进程
4. 子进程进入 __init 入口(在新 namespace 内):
     ├─ 设置 hostname (UTS namespace)
     ├─ mount --make-rprivate /   (避免挂载传播污染主机)
     ├─ pivot_root 到 merged 目录
     ├─ mount /proc /sys /dev (新 namespace 内的视图)
     ├─ 应用卷/绑定挂载
     └─ exec 用户命令 (/bin/sh) —— 成为容器内 PID 1
5. 父进程:
     ├─ 把子进程 PID 写入 cgroup,应用资源限制
     ├─ 配置网络 (veth pair, 一端入子进程 netns)
     ├─ 更新 config.json: status=running, pid, ip
     └─ 前台模式 wait;后台模式(-d)记录后返回
```

### 3.1 namespace 划分

| namespace | flag | 隔离内容 |
|-----------|------|---------|
| UTS | CLONE_NEWUTS | hostname / domainname |
| PID | CLONE_NEWPID | 进程号(容器内进程为 PID 1) |
| Mount | CLONE_NEWNS | 文件系统挂载点 |
| Network | CLONE_NEWNET | 网络栈(独立 eth0/路由表) |
| IPC | CLONE_NEWIPC | System V IPC / POSIX 消息队列 |
| User | （默认不开） | 后续增强:rootless |

### 3.2 cgroups（v2）

- 路径：`/sys/fs/cgroup/basalt/<container-id>/`
- 内存：写 `memory.max`
- CPU：写 `cpu.max`（如 `50000 100000` = 50%）
- 将容器 PID 1 写入 `cgroup.procs`
- 容器删除时移除该 cgroup 目录。
- 假设宿主机为 cgroup v2（统一层级）；若检测到 v1 需给出明确报错提示。

### 3.3 关键安全点

- `mount --make-rprivate /` 必须在 pivot_root 前执行，防止容器内挂载操作传播到主机。
- pivot_root 后卸载并删除旧根，避免容器逃逸到原主机文件系统。

---

## 4. 镜像与 overlayfs

### 4.1 阶段一：本地 rootfs 导入

```
basalt image import alpine.tar alpine:latest
├─ 解压 tar 到 images/alpine/latest/layer/
├─ 生成 manifest.json (记录层、创建时间、默认 cmd 等元数据)
└─ 存入 /var/lib/basalt/images/
```

### 4.2 overlayfs 挂载（run 时）

```
lowerdir = images/alpine/latest/layer/   (只读镜像层)
upperdir = containers/<id>/upper/         (容器可写层)
workdir  = containers/<id>/work/
merged   = containers/<id>/merged/        (容器 rootfs)

mount -t overlay overlay -o \
  lowerdir=<lower>,upperdir=<upper>,workdir=<work> <merged>
```

- 所有写入落到 upper 层；容器删除时卸载 overlay、删 upper/work，**镜像层不动**（可复用）。

### 4.3 阶段二：registry 拉取

```
basalt pull ubuntu:latest
├─ GET /v2/<name>/manifests/<tag>      解析 OCI manifest(含多层 digest)
├─ 逐层 GET /v2/<name>/blobs/<digest>  下载 layer tar.gz
├─ 按 digest 校验 + 解压成 lowerdir 层(多层叠加)
└─ 处理 token 认证(Docker Hub auth 流程)
```

- 多层镜像：overlayfs 的 `lowerdir` 支持多目录用 `:` 叠加（底层在右）。
- 镜像层按内容寻址存储，相同层多镜像共享。
- 阶段一先单层（导入 tar 当一层），阶段二再支持多层叠加。

---

## 5. 网络

### 5.1 默认 bridge 网络模型（类 docker0）

```
首次运行时初始化:
├─ 创建网桥 basalt0,子网 172.18.0.0/16,网关 172.18.0.1
├─ 启用 IP 转发: net.ipv4.ip_forward=1
└─ NAT: iptables -t nat -A POSTROUTING -s 172.18.0.0/16 ! -o basalt0 -j MASQUERADE

每个容器启动时:
├─ 创建 veth pair: vethXXX(host端) <-> eth0(容器端)
├─ vethXXX 挂到 basalt0 网桥
├─ eth0 移入容器 network namespace
├─ 容器内: 配 IP(顺序分配,如 172.18.0.2)、默认路由指向网关
└─ IP 分配记录写入 /var/lib/basalt/network/
```

### 5.2 端口映射 `-p 8080:80`

```
iptables -t nat -A PREROUTING -p tcp --dport 8080 \
  -j DNAT --to-destination 172.18.0.2:80
```

- 映射规则记入容器 config，容器删除时清理对应 iptables 规则与 IP 占用。

### 5.3 实现方式与取舍

- veth / bridge / route：用 `vishvananda/netlink` 库（纯 netlink syscall，**不 shell out `ip` 命令**）。
- iptables NAT/DNAT：**调用 `iptables` 命令**——这是工程务实取舍，也是唯一的命令封装例外（Go 原生操作 netfilter 过于复杂）。
- IP 分配：顺序分配 + 状态文件记录已用 IP，不引入复杂 IPAM。

---

## 6. 卷、状态持久化与 CLI

### 6.1 数据卷 volume

```
basalt volume create mydata           → /var/lib/basalt/volumes/mydata/
basalt run -v mydata:/data alpine     → bind mount 命名卷到容器内 /data
basalt run -v /host/path:/data alpine → bind mount 主机目录
```

- 卷挂载在 pivot_root **之前**，在容器 mount namespace 内 `mount --bind` 实现。

### 6.2 状态持久化（无 daemon 的关键）

`containers/<id>/config.json`：
```json
{
  "id": "...", "name": "...", "image": "alpine:latest",
  "cmd": ["/bin/sh"], "status": "running",
  "pid": 12345, "ip": "172.18.0.2",
  "ports": [{"host": 8080, "container": 80}],
  "mounts": [{"source": "...", "target": "/data"}],
  "cgroup_path": "...", "created_at": "...", "exit_code": null
}
```

- `ps` = 遍历 containers/ 读 config + 校验 pid 是否存活（`/proc/<pid>` 是否存在）。
- **状态对账（reconcile）**：进程退出但状态没更新时，`ps` 检测 pid 不存在则标记 `exited`。这是无 daemon 架构必须处理的点。

### 6.3 CLI 命令集

```
容器:  run / ps / stop / rm / logs / exec / inspect
镜像:  image import / images / pull / rmi
网络:  (自动管理,无需手动命令)
卷:    volume create / ls / rm
流水线: pipeline run <file.yaml>
内部:  __init  (隐藏,自举入口)
```

- **logs**：容器 stdout/stderr 重定向到 `containers/<id>/{stdout,stderr}.log`，`logs` 读该文件。
- **exec**：`setns` 进入目标容器的各 namespace 后执行命令（nsenter 语义）。

---

## 7. 流水线（基础档）

### 7.1 YAML 定义（类 GitLab CI，简化）

```yaml
# pipeline.yaml
image: alpine:latest          # 默认镜像(step 可覆盖)
workdir: /workspace           # 容器内工作目录
stages:
  - name: build
    image: golang:latest      # 覆盖默认镜像
    steps:
      - go build -o app .
  - name: test
    steps:
      - ./app --version
      - echo "done"
```

### 7.2 执行流程 `basalt pipeline run pipeline.yaml`

```
1. parser 解析 YAML → 内存中的 Pipeline 结构(stages 有序)
2. 创建共享工作目录: pipelines/<run-id>/workspace/
3. 按顺序遍历 stage:
   ├─ 调用 runtime 启动容器(用 stage.image)
   ├─ bind mount 共享 workspace → 容器内 workdir
   ├─ 依次执行 steps 命令(同一容器内顺序跑)
   ├─ 实时收集 stdout/stderr 打印到终端 + 落日志
   ├─ 任一 step 退出码 ≠ 0 → 整条流水线中止,标记 failed
   └─ stage 结束销毁该容器(workspace 数据留 host 侧,传给下一 stage)
4. 全部成功 → 标记 success,打印汇总
```

### 7.3 关键设计点

- **产物共享**靠同一个 host 侧 workspace 目录被每个 stage 容器 bind mount —— 这是 stage 间传递构建产物的机制。
- 每个 stage 一个独立容器（隔离环境），但共享 workspace。
- 流水线层只调用 runtime 公开接口，不碰底层内核机制，保持分层干净。
- run 记录持久化到 `pipelines/<run-id>/`，含每 step 状态与日志。

---

## 8. 实现阶段划分（建议顺序）

| 阶段 | 内容 | 验证目标 |
|------|------|---------|
| M1 | 项目骨架 + cmd 框架 + re-exec 自举 + 基础 namespace | `run` 能在 PID/UTS/MNT namespace 内跑一个进程 |
| M2 | rootfs（本地 tar 导入 + overlayfs + pivot_root） | 容器有独立隔离的文件系统 |
| M3 | cgroups 资源限制 | `--memory` / `--cpu` 生效 |
| M4 | 状态持久化 + ps/stop/rm/logs/exec/inspect | 完整容器生命周期管理 |
| M5 | 网络（bridge + veth + NAT + 端口映射） | 容器可访问外网、端口可映射 |
| M6 | 卷管理（volume + bind mount） | 数据持久化与共享 |
| M7 | 流水线（parser + executor） | YAML 顺序执行多 stage |
| M8 | registry 拉取（阶段二镜像 + 多层 overlay） | `pull` 真实镜像 |

---

## 9. 测试策略

- 单元测试：parser（YAML 解析）、IP 分配、状态对账逻辑、config 序列化等纯逻辑部分。
- 集成测试：需在 Linux 环境（root）真实执行 namespace/cgroup/overlay/网络操作；macOS 开发机无法跑这类测试，需用 Linux VM / 容器内特权环境 / 远程 Linux 主机。
- 测试隔离：集成测试使用临时 state 目录（非 `/var/lib/basalt`），结束后清理网桥/veth/iptables/cgroup 残留。

---

## 10. 已知风险与约束

1. **开发-运行平台差异**：开发机 macOS，运行/测试必须在 Linux。需尽早准备 Linux 测试环境（VM 或远程主机）。
2. **需 root 运行**：所有涉及 namespace/mount/网络的操作需 root 权限。
3. **cgroup v2 假设**：依赖宿主机为 cgroup v2 统一层级；v1 环境需明确报错。
4. **iptables 依赖**：网络 NAT/端口映射依赖宿主机已安装 iptables。
5. **资源清理**：无 daemon 架构下，异常退出可能残留 overlay 挂载 / veth / iptables 规则，需要在命令中做对账与清理。
