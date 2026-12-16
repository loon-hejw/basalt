# basalt 沙箱

`basalt sandbox` 为模型提供 `exec`、`read_file` 和 `write_file`。绑定共享工作区的任务还提供 `workspace_save` 和 `workspace_sync`。Linux 离线包同时提供 Firecracker 微虚拟机和免 KVM 的原生进程沙箱。Apple Silicon Mac 可使用原生离线包。各后端使用相同的终端和 MCP 工具，任务 ID 各自管理。

离线包中的管理入口为 `basalt sandbox`。将管理程序与解压后的 `runtime/` 放在同一目录。MCP 配置使用该程序的绝对路径，参数以 `sandbox` 开头。

企业内网可以用 `basalt server` 和 `basalt worker` 启动控制服务和多后端 Worker，按租户和用户分配会话与短作业。[部署、API 与容量试点](#cluster)

沙箱和 Pipeline 可通过 `--policy policy.yaml` 声明域名、凭据引用、文件访问和资源限制。[策略字段、凭据配置和 Linux Landlock](POLICY.md)

## Linux 离线发行包

在目标 Linux 主机选择与 CPU 匹配的 `basalt-sandbox-linux-arm64.tar.gz` 或 `basalt-sandbox-linux-amd64.tar.gz`，把归档和同名 `.sha256` 文件放在同一目录。下面以 ARM64 为例。发行包自带管理 CLI、客机服务、Firecracker、jailer、内核、ext4 模板、JuiceFS、磁盘工具、静态出口代理和 Debian 用户态工具。运行时可离线使用，目标机器免装 Go、Docker、Lima、Python 或 Node.js。

```sh
sha256sum -c basalt-sandbox-linux-arm64.tar.gz.sha256
tar -xzf basalt-sandbox-linux-arm64.tar.gz
cd basalt-sandbox-linux-arm64
./basalt sandbox --driver container doctor
id=$(./basalt sandbox --driver container create)
./basalt sandbox --driver container exec "$id" -- ls -A
./basalt sandbox --driver container exec "$id" -- python -c 'import sys; print(sys.prefix)'
```

### 在多个 AI 会话之间保存项目文件

创建任务时用 `--workspace` 指定长期保留的项目。下面在 Linux 容器后端打开同一用户的两个会话。macOS 使用相同命令并使用 `--driver native`。Firecracker 使用 `sudo basalt sandbox create --storage nfs` 加上相同的工作区参数，工具命令使用 `basalt sandbox`。

```sh
a=$(./basalt sandbox --driver container create --workspace sales --tenant acme --owner alice)
b=$(./basalt sandbox --driver container create --workspace sales --tenant acme --owner alice)
./basalt sandbox --driver container exec "$a" -- sh -c 'echo draft > report.txt'
./basalt sandbox --driver container workspace save "$a"
./basalt sandbox --driver container workspace sync "$b"
./basalt sandbox --driver container exec "$b" -- cat report.txt
```

- 新会话读取最新发布的版本。已有会话只在主动同步或保存时更新。Shell、Python、MCP 和 `put` 产生的项目文件参加同一次合并，包括二进制文件。每级目录中的 `.venv`、`node_modules`、`.git` 和 `__pycache__` 归各自会话。系统盘、home 和临时目录也各自独立。
- 保存和同步返回 JSON。不同文件自动合并，相同内容只保存一次。同一路径的不同修改或删除与修改相撞时，整批草稿留在本地。响应包含 `status: conflict`、冲突路径和最新 `revision`，CLI 退出码为 2。可以先复制草稿，再用 `workspace sync "$b" --revision REV --resolve report.txt` 采用共享版本。用 `workspace save "$b" --revision REV --resolve report.txt` 提交明确选择的本地版本。多条路径可重复传 `--resolve`。这期间有新提交时返回 `stale_revision`，重新同步查看冲突。MCP 的两个工具接收可选的 `revision` 和 `resolve` 路径数组，冲突也返回结构化结果。
- 本地模式默认使用 `local` 租户和宿主操作账号的 UID。企业应用应在鉴权后由可信管理进程提供 `--tenant` 和 `--owner`，并在允许连接任务前核对调用方归属。MCP 绑定到已创建的任务。各会话使用相同的存储配置、租户、用户和项目名才能共享文件。
- 原生后端用 `--storage PROFILE` 选择目录或 S3，默认使用发行目录下的本地存储。远程目录须支持跨客户端的 POSIX 文件锁及原子替换。直接使用 S3 时，服务须支持 `If-Match` 和 `If-None-Match` 条件写入。Firecracker 默认将项目版本保存在已经验证的 NFS 或 JuiceFS 挂载中。也可以在相应磁盘 profile 下配置 `workspace_storage`，其字段与原生目录或 S3 profile 相同。
- `workspace save` 发布项目文件。`stop` 和原生的 `sync ID` 保存该任务自己的运行环境与草稿。其他会话只能取得已发布的版本。原生任务从远程备份在新机器上恢复时，用 `start --storage PROFILE --workspace NAME --tenant TENANT --owner USER ID` 重新指定相同归属。删除任务后，发布过的工作区仍可用于创建新会话。

分叉已准备好环境的会话时，使用 `sandbox fork --count 3 ID`。通过 `sandbox merge CHILD` 将选中的项目改动合入父会话。子沙箱继承 Claim 到期时间。合并时每份传输归档的压缩与展开大小上限均为 1 GiB，最多容纳 100,000 个条目。控制面在同一时刻处理一个跨节点合并，为临时归档和展开目录预留 8 GiB 预算。[分叉与 Firecracker 启动](guest-fork.md)

### 选择驱动和镜像

```sh
basalt sandbox run --driver container --image alpine:latest -- cat /etc/alpine-release
sudo basalt sandbox run --driver microvm --storage nfs --image alpine:latest -- cat /etc/alpine-release
basalt sandbox create --driver native --template bundle
```

Linux 的 `container` 可使用离线 Bundle 或 OCI 镜像，`microvm` 可使用配置中的 `development` 模板或 OCI 工作负载盘。Firecracker 从可信模板启动 guest，另挂只读 ext4 镜像盘。使用 OCI 或 Pipeline 时，请安装本版发行包附带的 guest。镜像的 Env、WorkingDir 和默认命令随 OCI 清单加载。通过 `BASALT_ROOT` 可指定本机镜像与 Pipeline 记录目录，通过 `BASALT_BUNDLE` 可指定解包目录。

Linux 沙箱默认隔离网络。加入 `--network egress` 后，任务通过自身命名空间中的 `127.0.0.1:3128` 访问过滤代理。可通过 `allow_domains` 限定域名，参见[沙箱策略](POLICY.md)。前台作业也支持 `basalt run --image alpine:latest --network egress -- COMMAND`。常驻服务使用 `run -d`、bridge 和端口映射。新建 Linux 用户命名空间任务和 MicroVM 命令默认最多使用 512 个进程和线程，显式的 `pids_max` 取策略校验后的值。普通用户应将 `BASALT_CGROUP_ROOT` 指向已委派 pids 控制器的可写空子树。设置 CPU 或内存上限时还需委派对应控制器。

### 可写 OCI 根盘与磁盘配额

`container` 和 `microvm` 均可在创建时加 `--writable-root`。每个实例的 OverlayFS 私有层保存系统目录中的改动，底层镜像可供其他实例复用。普通 `exec` 以 UID 1000 运行，写入受镜像中目录所有者与权限约束。先更新 Firecracker 可信启动模板和需继续使用的旧任务根盘中的 guest，再升级 Worker。可写 OCI 任务需要启用 `guest_init` 和 `guest_writable_root`。Worker 在接收工具调用前验证 guest 的封盘协议，停机完成后才允许复制或迁移根盘。启用装包的任务通过独立管理入口运行包管理器。arm64 默认使用 Firecracker 的 `ttyS0` 并保留早期控制台，自定义内核可通过 `guest_console` 选择 `ttyAMA0` 或 `hvc0`。

```sh
id=$(sudo basalt sandbox --driver microvm create --storage nfs --image debian:bookworm-slim \
  --writable-root --allow-package-install --network egress)
sudo basalt sandbox --driver microvm install "$id" curl
sudo basalt sandbox --driver microvm exec "$id" -- curl --version
sudo basalt sandbox --driver microvm stop "$id"
sudo basalt sandbox --driver microvm start "$id"
```

管理端按镜像选择 apt、apk、dnf 或 yum。软件源必须能通过任务的出口策略访问，也可使用镜像内的离线软件源。管理 RPC 只接收仓库包名。集群需要所有者身份、`manage` 权限和创建时的授权。安装包及其脚本写入该 VM 的私有根盘。重启保留这些文件。

Linux container 的 `--disk N` 以 GiB 为单位。将 worker 的任务状态目录放在已挂载且启用项目硬配额的 XFS 上，运行管理进程的账户须能设置项目限额。可用 `findmnt -T /path/to/state` 确认挂载点，再用 `xfs_quota -x -c 'state -p' MOUNTPOINT` 核对 Accounting 和 Enforcement。workspace、home、tmp 和可写镜像层共用每任务的预算。限额模式使用任务自有目录，外部依赖缓存只允许只读挂载。本地省略 `--disk` 可使用普通文件系统。

集群新建 container 会话和 job 默认使用 8 GiB 硬限额，调度器按照 worker 上报的 `hard_disk_quota` 选择节点。旧 Pipeline 的隐式 3 GiB 仍是阶段数据传输预算。多租户部署可设置控制面 `policy_ceiling.disk_gib` 为所有 container 阶段施加硬限额，也可在单个阶段规格声明 `hard_disk_quota: true`。

已有本地记录可用 `sandbox start ID` 重启。用远端私有归档在新 container 节点恢复时提供同一 OCI 内容、存储和原始限额，例如 `basalt sandbox --driver container start --storage shared --image app:release --writable-root --disk 2 ID`。归档恢复 workspace、home 和镜像私有层，重新创建临时目录。

### 普通用户运行原生进程沙箱

`--driver container` 使用 Linux 用户、挂载、PID、网络、IPC 和 UTS 命名空间，与宿主共享内核。运行用户需要发行目录的写权限，正常模式需要内核允许该用户创建用户命名空间。受主机策略限制时，`doctor` 检测 Landlock，离线 bundle 的任务可用 `allow_landlock: true` 显式启用降级模式。任务内的 `/usr` 和系统配置来自离线包并只读，`/workspace`、`/home/sandbox` 和 `/tmp` 分属各任务。`/dev` 与 `/run` 各使用 1 MiB 的只读、禁止执行的 tmpfs。`/dev/shm` 是独立的 64 MiB 可写共享内存，也禁止执行。容器 Pipeline 的工作区挂载路径须位于 `/dev`、`/proc` 和 `/run` 之外。工具以任务内 UID 1000、零 capabilities 运行，默认命令搜索从 `/workspace/.venv/bin` 开始。

默认关闭外部网络。`basalt sandbox --driver container create --network egress` 为任务提供经过地址检查的 HTTP(S) 代理。外部连接由管理进程发起，存储凭据留在宿主侧。命令超时或退出时，一起回收其 PID 命名空间内的子进程。该模式适用于进程级隔离，需要独立内核和 VM 资源配额时使用 Firecracker。

MCP 客户端将 `command` 设为解压目录中 CLI 的绝对路径，并传入 `["sandbox", "--driver", "container", "mcp", "TASK_ID"]`。终端使用 `basalt sandbox --driver container exec ID -- COMMAND`。原生后端复用下文的目录或 S3 工作区快照配置，命令分别是 `basalt sandbox --driver container create --storage PROFILE`、`basalt sandbox --driver container sync ID`、`basalt sandbox --driver container stop ID` 和 `basalt sandbox --driver container start --storage PROFILE ID`。快照含 `.venv` 和项目内安装的工具。Linux 原生后端在不同安装目录中均使用相同的任务内路径。

### 在 KVM 节点离线安装 Firecracker

在有 `/dev/kvm` 和 cgroup v2 的 Linux 节点，以管理员身份从解压目录运行：

```sh
sudo bash ./scripts/install-runtime.sh --bundle .
sudo basalt sandbox --driver microvm doctor
```

安装脚本使用宿主的 Bash 和标准用户管理命令，注册 VMM 账号，安装包里的程序、内核和已经包含 Python 虚拟环境的 ext4 模板。版本化资源和配置样例在 `/opt/basalt-sandbox/releases/`，已有的 `/etc/basalt-sandbox/config.json` 会保留。按下文配置 NFSv4 或 S3/JuiceFS 的远程系统盘。NFS 方式可从解压目录调用随包的 `scripts/mount-storage.sh nfs`。S3/JuiceFS 方式需要现有的桶、元数据服务和宿主 FUSE 支持。

```sh
id=$(sudo basalt sandbox create --storage nfs)
basalt sandbox exec "$id" -- ls -A
basalt sandbox exec "$id" -- python -c 'import sys; print(sys.prefix)'
sudo basalt sandbox stop "$id"
```

Linux 上的 `basalt sandbox` 默认使用 Firecracker，也可通过 `--driver microvm` 显式选择。创建微虚拟机需要可用的 KVM 设备。无 KVM 的 Linux 节点可使用 `--driver container`。

### 维护者构建 Linux 发行包

从 `sandbox/` 运行 `make linux-release GOARCH=arm64` 或 `make linux-release GOARCH=amd64`。构建机需要 Go 1.25+、Python 3、Bash 和可以执行目标架构镜像的 Docker。构建时从锁定摘要的 Debian 基础镜像和签名软件源取得工具，按 `scripts/linux-assets.lock` 校验 Firecracker、内核和 JuiceFS。最终组装容器关闭网络。发行包内的 `runtime/sources.lock` 记录实际软件版本和原生网络代理程序摘要，归档与 SHA-256 文件输出到 `bin/`。

## 在 Apple Silicon Mac 运行

现有发行包使用 Seatbelt 运行原生任务。Linux OCI 路线的两套原型已完成对照测试，记录包括 VZ 与现有 guest 的互通、文件持久性、资源限制和启动时间。[macOS microVM 评估](../docs/specs/2026-12-01-macos-microvm-evaluation.md)

将发行包解压到当前用户可写的位置。CLI、Bash、GNU 文件工具、Python、pip、Node.js、npm、Git 和 curl 均随包提供。普通用户可以直接离线创建任务，免装 Lima、Docker、Linux 和 Homebrew。以下命令从发行包及校验文件所在目录执行。

```sh
shasum -a 256 -c basalt-sandbox-darwin-arm64.tar.gz.sha256
tar -xzf basalt-sandbox-darwin-arm64.tar.gz
cd basalt-sandbox-darwin-arm64
./basalt sandbox doctor
id=$(./basalt sandbox create)
./basalt sandbox exec "$id" -- ls -A
./basalt sandbox exec "$id" -- python -c 'import sys; print(sys.prefix)'
./basalt sandbox exec "$id" -- bash -c 'printf "hello\n" > greeting.txt'
./basalt sandbox get "$id" greeting.txt ./result.txt
```

`doctor` 成功时退出码为 0。`ls -A` 会显示任务自己的 `.venv`，导入本地 wheel 可用 `put` 和 `exec "$id" -- pip install --no-index 文件名.whl`。终端直接运行命令使用 `exec`。MCP 客户端通过标准输入输出启动同一发行包中的程序，配置中的路径和 ID 换为实际值。

```json
{
  "mcpServers": {
    "task": {
      "command": "/absolute/path/basalt-sandbox-darwin-arm64/basalt",
      "args": ["sandbox", "mcp", "TASK_ID"]
    }
  }
}
```

每次执行都应用 macOS Seatbelt 策略。工具按任务的 `.venv/bin`、发行包的 `runtime/bin` 顺序查找。系统加载器、系统库、证书以及脚本使用的 `/usr/bin/env` 和 POSIX shell 由 macOS 提供。每个任务只可写自己的 `workspace`、`home` 和 `tmp`，宿主环境变量、存储凭据与其他任务目录不授予工具。默认断网。`create --network egress` 显式允许经代理访问公网 HTTP 80 和 HTTPS 443，代理拦截回环、内网、宿主地址及配置的存储端点。单次命令默认限时 120 秒，每个输出流上限 64 KiB。

此后端与宿主共享内核，适用于本地模型工具。CPU、内存和磁盘的 VM 级配额仅由下文的 Linux 后端提供。macOS 已将 `sandbox-exec` 标为弃用，升级系统后可运行 `doctor` 检查实际策略。采用相同 macOS 沙箱机制的实现可参阅 [Anthropic Sandbox Runtime](https://github.com/anthropics/sandbox-runtime#how-it-works)。

### Mac 工作区存储

默认任务持久化到发行目录里的 `data/tasks/<id>/`。需要远程存储时，在 CLI 旁放置 `config.json`。文件系统方式填写宿主已挂载、可写的目录，S3 方式填写已创建的桶和区域。AWS S3 可以省略 `endpoint`。管理进程使用 AWS SDK 默认凭据链，支持环境变量、共享配置和 IAM 角色。

```json
{
  "storage": {
    "nas": {"directory": "/Volumes/sandbox-share/workspaces"},
    "s3": {"endpoint": "https://s3.example.org", "bucket": "sandbox", "region": "us-east-1", "prefix": "workspaces"}
  }
}
```

```sh
id=$(./basalt sandbox create --storage nas)   # 也可以选择 s3
./basalt sandbox exec "$id" -- bash -c 'echo saved > result'
./basalt sandbox sync "$id"                 # 上传快照，任务继续运行
./basalt sandbox stop "$id"                 # 上传成功后进入 stopped
./basalt sandbox start "$id"                # 拉取快照并校验后替换本地工作区
./basalt sandbox exec "$id" -- cat result
```

Mac 以压缩快照保存整个 `workspace`，含隐藏文件、`.venv` 和项目内的 `node_modules`。`home` 和 `tmp` 保留在本机。上传失败会保留本地数据，`list` 中停机任务显示 `sync-pending`。修复存储访问后执行 `sync ID` 即可完成停机。下载或校验失败会保留原工作区。

对已停止的远程存储任务，`rm ID` 只清理本地副本。用 `start --storage nas ID` 或 `start --storage s3 ID` 可按原 ID 恢复，恢复出的任务默认断网。迁移前先在原机成功停机，一份远程快照同一时间交给一台主机写入。目标机使用相同的 ARM64 运行包和绝对安装路径，Python 虚拟环境和包入口会记录解释器路径。首次创建任务前可自由选择发行目录的位置。

### 从源码构建 Mac 发行包

维护者在 Apple Silicon Mac 上准备 Xcode Command Line Tools 和 Go 1.25+，从 `sandbox/` 执行以下命令。首次构建需要联网获取校验过的上游源码、GNU 补丁和 Go 模块。源码版本、下载地址及 SHA-256 记录在 `scripts/macos-sources.lock`。编译日志在 `bin/macos-build/`，发行包包含上游许可文件。

```sh
make macos-release
make macos-e2e
```

归档及其 SHA-256 写入 `bin/`。端到端测试会解压归档，清空宿主工具搜索路径，离线安装本地 Python/npm 包，检查 MCP、任务权限、命令超时，并通过目录和测试专用的本地 S3 端点验证上传、重试和恢复。运行发行包只需要解压后的目录和系统自带的 macOS 组件。

## Linux/KVM 微虚拟机

仓库原有容器运行时使用 Linux namespaces 和 cgroups。沙箱的 Linux 后端采用 Firecracker，每个任务引导自己的 Linux 内核并使用远程 ext4 系统盘。正常停机后，同架构的另一台 Linux/KVM 主机可以按原 ID 冷启动，继续使用工作区、主目录与已安装的依赖。[Firecracker 官方架构与使用项目](https://firecracker-microvm.github.io/)

### 编译管理 CLI 与客机程序

在 macOS 或 Linux 上，从 `sandbox/` 目录用 Go 1.25+ 编译本机管理 CLI 并运行通用测试。Mac 上查看帮助和运行这些测试只需 Go。

```sh
mkdir -p bin/native
go build -o bin/native/basalt ../cmd/basalt
./bin/native/basalt sandbox --help
make test
```

`make build GOARCH=arm64` 生成部署到 Linux 的 `bin/basalt`、客机程序 `bin/basalt-guest` 和原生网络代理 `bin/basalt-proxy`。x86-64 节点使用 `GOARCH=amd64`。

### 构建并安装 Linux 计算节点

需要 Linux/KVM、cgroup v2、Go 1.25+ 和 root 管理权限。以下命令从 `sandbox/` 目录执行。管理员在每台计算节点安装运行时，构建机和客机使用相同 CPU 架构。标准模板包含 Bash、Git、curl、Node、npm 和已创建的 Python 虚拟环境。模型可直接调用 `/workspace/.venv/bin/python` 和 `/workspace/.venv/bin/pip`。

```bash
make build workload
sudo apt-get update
sudo apt-get install -y debootstrap debian-archive-keyring e2fsprogs nfs-common fuse3 curl
sudo ./scripts/install-runtime.sh
sudo install -m 0755 bin/basalt /usr/local/bin/
sudo install -m 0755 bin/lksb-workload /usr/local/bin/
sudo ./scripts/build-template.sh bin/basalt-guest /opt/basalt-sandbox/development.ext4
sudo basalt sandbox doctor
```

安装脚本校验 Firecracker、配套 jailer、内核和 JuiceFS 的 SHA-256，将 `basalt-proxy` 安装到 `/usr/local/bin` 供纯 OCI 节点使用，并保留专用 VMM 账号 UID/GID 51001。模板脚本从 Debian 签名软件源创建一个新的只读基础镜像。将同一内核、模板版本和配置分发到参与迁移的节点。任务运行时由 jailer 以专用账号执行 VMM，并使用 Firecracker 默认 seccomp。每一次 `create` 和 `start` 都在客机的执行服务就绪后才返回成功。[Firecracker jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md)

### 准备 Linux 远程系统盘存储

在受信任的计算节点上挂载存储。将 [配置示例](examples/config.json) 安装到 `/etc/basalt-sandbox/config.json`，填入实际挂载点和服务主机名。跨节点使用相同的 profile 名称。每个已配置 profile 的 `protected_hosts` 填写其存储及管理端点，包括 S3 与 PostgreSQL 的主机名。代理需要能够解析这些名称。额外的专网或 VPN 地址段可写入 `deny_cidrs`。

**NFSv4。** 为沙箱分配一个只允许受信计算节点访问的同步可写导出，使用服务端文件锁。开启 root squash 时，给映射用户创建任务目录的权限，并通过 `anongid=51001` 或继承组权限配置磁盘所属组。任务目录为 `0700`，单块磁盘为 `0660`。

```bash
sudo ./scripts/mount-storage.sh nfs nfs.example.org:/sandbox /mnt/lksb-nfs
```

**S3 兼容对象存储。** 在受信任的管理端准备独立的桶和 JuiceFS 元数据库。桶保存块数据，PostgreSQL 保存文件及锁的元数据，恢复需要两者。下面的 `format` 仅在首次创建指定卷时执行。通过环境提供已限定到该桶的 `ACCESS_KEY` 和 `SECRET_KEY`，以及专用数据库角色的 `META_PASSWORD`。`META_URL` 填写带用户名、空密码槽和实际 TLS 设置的 PostgreSQL URL。[JuiceFS 架构](https://juicefs.com/docs/community/architecture/)

```bash
# 在本地开发环境先注册 basalt-sandbox，然后执行
local-pg guard basalt-sandbox
eval "$(local-pg env basalt-sandbox --target host --format shell)"
export META_PASSWORD="$LOCAL_PG_PASSWORD"
export META_URL="postgres://${LOCAL_PG_USER}:@${LOCAL_PG_HOST}:${LOCAL_PG_PORT}/${LOCAL_PG_DATABASE}?sslmode=disable"

# BUCKET_URL 的示例为 https://s3.example.org/basalt-sandbox
sudo --preserve-env=META_PASSWORD,ACCESS_KEY,SECRET_KEY juicefs format --no-update \
  --storage s3 --bucket "$BUCKET_URL" "$META_URL" basalt-sandbox
sudo --preserve-env=META_URL,META_PASSWORD ./scripts/mount-storage.sh s3 /mnt/lksb-s3
```

本地 PostgreSQL 项目在 `~/.local/share/local-pg/projects.json` 登记，使用独立数据库、角色和密码。Mac 上的共享 PostgreSQL 在宿主 `127.0.0.1:55433` 监听；在可信 Lima 节点使用回环 SSH 反向转发将其映射至节点内相同地址，元数据凭据只传给这些节点的 JuiceFS 客户端。生产环境使用部署方提供的元数据库、授权和 TLS 设置。

每个任务在所选挂载点下拥有 `<id>/root.ext4`、`task.json` 和 `writer.lock`。启动时按 Linux mount ID 验证并固定真实挂载。S3 模式还检查 JuiceFS 实际的后端类型和客户端异步写回开关。客机刷盘通过 Firecracker `Writeback` 传递到后端。运行中需要持久化新文件时，应用可使用文件和父目录的 `fsync`，或对该文件系统执行 `sync`。[Firecracker 块缓存](https://github.com/firecracker-microvm/firecracker/blob/main/docs/block.md)

### 创建、使用和迁移 Linux 任务

```bash
id=$(sudo basalt sandbox create --storage nfs)
# 或选择 --storage s3。默认 2 vCPU、2048 MiB 内存、8 GiB 完整根盘
basalt sandbox put "$id" ./input.py input.py
basalt sandbox exec "$id" -- ls -A
basalt sandbox mcp "$id"       # 由客户端作为 stdio 子进程启动
basalt sandbox get "$id" result.txt ./result.txt
sudo basalt sandbox list
sudo basalt sandbox stop "$id"
# 在另一台已配置相同存储 profile 和内核的计算节点执行
sudo basalt sandbox start "$id"
```

用日常用户通过 `sudo` 创建或启动任务。MCP 和文件传输套接字归该用户所有；管理员的停机套接字仅 root 可访问。MCP 连接关闭后任务仍可继续使用。`rm <id>` 会删除已经停机任务的远程系统盘。

工具进程以 UID 1000 运行，初始目录是 `/workspace`。`exec` 接受 `args` 参数数组，Shell 语法通过 `["/bin/bash","-c","..."]` 运行；输出包含退出码、stdout、stderr、超时和截断标志。默认超时 120 秒，上限 600 秒，每个输出流最多 64 KiB。命令及其子进程归入独立 cgroup。`read_file` 和 `write_file` 处理工作区内的 UTF-8 文件，`put/get` 支持二进制，单文件上限 8 MiB。`get` 只能创建新的宿主目标文件。

本地 Linux MCP 配置如下，将 `TASK_ID` 替换为具体任务。客户端应将这组受限工具授予模型，客户端额外注册的宿主 Shell 和文件工具由其自身权限设置控制。

```json
{
  "mcpServers": {
    "task": {
      "command": "/usr/local/bin/basalt",
      "args": ["sandbox", "mcp", "TASK_ID"]
    }
  }
}
```

在终端手动调试时，运行 `basalt sandbox mcp "$id"`，粘贴下面一行，按回车。

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"terminal-check","version":"1"}}}
```

收到含有 `serverInfo` 的响应后，在同一个连接中发送下面两行。`exec` 在客机的 `/workspace` 中执行 `ls -A`，可从响应的 `structuredContent.stdout` 查看目录内容。

```jsonl
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"exec","arguments":{"args":["ls","-A"]}}}
```

长命令可在 `tools/call.params._meta.progressToken` 中提供字符串或数字。客户端会在命令运行时收到带相同 token 的 `notifications/progress`。其中 `message` 以 `stdout` 或 `stderr` 标识输出来源，`progress` 为递增的通知序号。最终响应保留退出码、超时和截断标志，并返回 `structuredContent.execution_id`。远程 MCP 使用 Streamable HTTP 客户端接收 SSE。省略 token 时仍然只返回最终结果。

`resources/list` 列出当前沙箱的工作区目录和命令日志索引。使用 `resources/read` 读取 `basalt://sandbox/TASK_ID/workspace?path=src` 可查看子目录清单，使用 `basalt://sandbox/TASK_ID/logs/EXECUTION_ID` 可读取该命令的最终输出。目录清单和日志索引每页最多 256 条，响应中的 `next` 可作为下一页的 `after` 参数。文件树遵守工作区读取策略，将符号链接显示为独立条目。每任务最多保留 1,000 条或 32 MiB 命令日志，任一限额先达到时淘汰最早记录。HTTP MCP 接受最多 12 MiB 的请求，单文件写入上限为 8 MiB。

从 Mac 连接远程 Linux/KVM 主机时，MCP 客户端可以直接启动 SSH 子进程。使用在计算节点创建或启动该任务的账号，`-T` 保留 MCP 所需的标准输入输出。此方式无需在 Mac 安装 Lima。

```json
{
  "mcpServers": {
    "task": {
      "command": "ssh",
      "args": ["-T", "user@linux-host", "/usr/local/bin/basalt", "sandbox", "mcp", "TASK_ID"]
    }
  }
}
```

任务拥有独立内核、磁盘和回环网络。`vsock` 承载工具 RPC 和公网出口，宿主文件、模型 API 密钥、管理套接字和存储凭据留在管理侧。支持代理的工具通过回环代理访问公网 HTTP 80 和 HTTPS 443。宿主代理检查解析结果、固定实际拨号 IP，并拦截宿主接口、私网、元数据地址和配置的服务端点。已导入任务的内容可通过获准的公网连接上传。[Firecracker vsock](https://github.com/firecracker-microvm/firecracker/blob/main/docs/vsock.md)

迁移前在原主机完成 `stop`。成功响应表示客机已确认刷盘、VMM 已退出、宿主已同步系统盘并释放远程独占锁。`running`、`starting` 或 `faulted` 记录带有原主机身份。发生失联或存储故障时，先用 `basalt sandbox inspect ID` 查看 `state`，再检查远程存储中 `<id>/task.json` 的 `host`、`failure` 和原节点的 VMM 日志；须先确认原 VMM 已停止写入并核查远程盘，再由管理员处理遗留占用。

### 在 Mac 上联调 Linux/KVM 后端（可选）

M3 或更新 Apple Silicon 与 macOS 15+ 支持这里使用的 Lima 嵌套虚拟化。计算节点使用 plain 模式和空宿主挂载列表。在 Mac 上编译 Linux 二进制，通过 `limactl copy` 传递构建产物。以下示例从 `sandbox/` 执行。[Lima 虚拟化配置](https://github.com/lima-vm/lima/blob/master/templates/default.yaml)

```bash
limactl start -y --name=basalt-sandbox-a lima.yaml
make build workload GOARCH=arm64
limactl copy -r bin scripts basalt-sandbox-a:/tmp/
limactl shell --workdir=/tmp basalt-sandbox-a
```

在 Linux 节点按上文安装依赖，以 `/tmp/scripts` 和 `/tmp/bin` 为输入构建模板并配置存储。Mac 客户端使用 `limactl` 作为 MCP 的 `command`，`args` 为 `["shell","--workdir=/","basalt-sandbox-a","--","/usr/local/bin/basalt","sandbox","mcp","TASK_ID"]`。

本机联调环境使用 `basalt-sandbox-a`、`basalt-sandbox-b` 两个计算节点和 `basalt-sandbox-store` 独立 NFS 服务端。A 的回环 S3 服务使用 SeaweedFS，JuiceFS 元数据连接 Mac 上的共享 PostgreSQL。三个节点的存储通信通过回环 SSH 转发。关闭开发环境前，对运行的任务执行 `stop`。重启 Mac 后，在仓库运行以下命令可重建已有开发环境的转发和挂载，再用 `start` 恢复已停机的任务。

```bash
bash sandbox/examples/reconnect-lima-lab.sh
```

在 Linux 节点从仓库根目录使用 `go test ./...` 运行统一模块测试。在配置了相同远程后端的两台测试节点安装 `lksb-workload` 后，可在 Mac 上运行 `./tests/e2e.sh basalt-sandbox-a basalt-sandbox-b`。验收使用真实 MCP 客户端安装固定版 Python/npm 依赖、检查权限和命令超时、拒绝第二个磁盘写入者。第二台节点在任务运行时只读校验刚刷盘的文件内容，并在迁移后再次验证工作区、主目录和依赖。成功后清理本轮创建的测试任务。

<a id="cluster"></a>

## 多后端集群与远程 Pipeline

远程 CLI 通过 HTTPS 控制面操作当前租户及归属人的会话。将 `BASALT_SERVER`、`BASALT_TOKEN` 指向部署地址和 Bearer 凭证，使用私有 CA 时设置 `BASALT_CA`。也可传入 `basalt sandbox --client-config client.json`，配置键为 `server`、`token` 和 `ca`。保存凭证的配置文件使用 `0600`。连接选项位于子命令之前，命令行的 `--server` 和 `--ca` 优先于环境变量，环境变量优先于配置文件。

```sh
basalt sandbox --server "$BASALT_SERVER" claim --idempotency-key demo-1 python
basalt sandbox ps
basalt sandbox logs "$id"
basalt sandbox fork --idempotency-key branch-1 "$id"
basalt sandbox merge "$child"
basalt sandbox preview "$id" 8080
basalt sandbox release "$id"
```

`claim` 返回会话 ID，`fork` 返回子会话 ID 列表。用同一个幂等键重试同一次认领或分支操作。合并冲突以退出码 2 和 JSON 路径列表返回。预览需要先配置独立 HTTPS 域，在策略中允许目标端口，并在沙箱内启动相应服务。[部署与策略](POLICY.md) · [客户端和终端示例](../sdk/README.md) · [OpenAPI](../docs/openapi.yaml)

控制面用 PostgreSQL 记录租户、资源预留、节点、作业结果和阶段执行状态。Worker 使用 mTLS 上报能力并接收分配。Worker JSON 的 `drivers` 可指定 Linux 的 `["container"]`、KVM 节点的 `["microvm","container"]`，或 macOS 的 `["native"]`。省略该字段时按本机条件探测。`state_root` 指定本地任务和镜像存储目录，`bundle` 指向解包的离线运行时，`vm_config` 指向 Firecracker 的宿主配置。控制面和 Worker 使用同一版本的心跳协议。

会话或作业请求可设置 `driver` 和 `image`，省略驱动沿用 Firecracker。容器和 Seatbelt 默认使用 `local`，恢复时返回原节点。使用相同架构、运行时版本和远程存储 profile 的节点可恢复已停机的会话。Firecracker 冷恢复还要求内核摘要、架构和模板版本匹配。Seatbelt 使用本地真实工作目录，Pipeline 脚本可用相对路径访问阶段产物。

远程 Pipeline 从 `BASALT_TOKEN` 读取具有 read、manage 和 execute 权限的凭证。命令在本机保留运行记录与日志。每个阶段上传工作区、流式执行、取回产物并回收实例。控制面持久化阶段执行标记，断线时返回执行状态未知，防止命令重复执行。使用系统 CA 时，客户端按 `--server` 的 URL 主机名验证证书。显式指定集群 `--ca` 时，客户端验证控制面证书的 `basalt-server` 身份。

```sh
basalt pipeline run --driver container --server https://ci.example:8443 --ca ca.pem pipeline.yaml
basalt pipeline run --driver microvm --storage nfs pipeline.yaml
```


### 依赖缓存

在声明缓存的阶段指定包管理器、访问模式和工作区内的锁文件。Linux 把缓存挂在 `/cache/pip`、`/cache/npm` 或 `/cache/gomod`。三个后端都会设置对应的 `PIP_CACHE_DIR`、`npm_config_cache`、`GOMODCACHE`，包括通过 Seatbelt 授权实际目录的 macOS 后端。跨平台脚本可以直接使用包管理器的默认命令。

```yaml
cache_project: payments
context: ./src
stages:
  - name: install
    cache_mounts:
      - {tool: npm, mode: locked, lockfile: package-lock.json}
    steps:
      - npm ci --no-audit --no-fund
  - name: offline-test
    cache_mounts:
      - {tool: npm, mode: readonly, lockfile: package-lock.json}
    steps:
      - npm ci --offline --no-audit --no-fund
      - npm test
```

```sh
basalt pipeline run --driver native --network egress pipeline.yaml
basalt sandbox --driver container create --cache-project payments \
  --cache-mount pip:locked:requirements.txt
```

会话首次执行命令前，使用 `sandbox put ID 本地文件 requirements.txt` 或绑定工作区提供锁文件。具有 `--workspace` 的会话默认按工作区名称划分缓存。缓存键包含租户、所有者、项目、平台、运行时或镜像、工具、锁文件路径及其 SHA-256。锁文件内容变化时会建立新缓存。不同节点上的缓存独立。

`locked` 在同一键上串行执行写入，成功退出后以原子操作发布按内容寻址的归档。失败或超时会丢弃本次写入。`readonly` 通过独立的只读目录使用已发布内容。临时检出目录随执行结束清理，覆盖同一键后回收旧归档。建议需要向缓存写入索引的包管理器使用 `locked`。集群的 `disk_gib` 还用于限制阶段传输量。要为 container 配置外部缓存以外的硬磁盘限额，请设置 `hard_disk_quota: true` 或声明策略 `disk_gib`，此时需使用支持 XFS 项目配额的 Worker，并将外部缓存设为 `readonly`。缓存存放在 Worker 状态目录旁的 `dependency-caches` 中，Firecracker 宿主配置的 `cache_root` 默认为 `/var/lib/basalt/dependency-caches`。系统在发布前复核锁文件摘要。集群令牌需显式具有 `cache_publish` 权限才能使用 `locked`。普通构建可用 `readonly` 复用已发布的内容。

Firecracker 依赖缓存要求启用 `guest_init`，且 Worker 和 `basalt-guest` 均支持 v2 缓存传输协议。升级时，先更新启动模板和仍需运行缓存任务的旧任务根盘中的 `basalt-guest`，再用配套版本的 Worker 运行缓存任务。

取消使用缓存的命令后，Worker 仍会请求清理本次临时检出。客机处理删除请求后，再收到同一次检出的上传就会返回 `410 Gone`。删除失败的条目会在同一 VM 下次检出缓存前重试。若停机时等待工具退出超时，宿主先终止 Firecracker，让挂起的删除请求退出，再完成清理、释放任务写锁，并向调用方返回超时错误。

宿主依赖缓存默认单项 1 GiB、每租户 4 GiB、整节点 16 GiB。Worker 可用 `BASALT_CACHE_ENTRY_BYTES`、`BASALT_CACHE_TENANT_BYTES` 和 `BASALT_CACHE_NODE_BYTES` 设置字节预算。活动检出占用预留额度，空间不足时优先回收最久未用的空闲项。Linux 缓存检出使用 XFS 项目配额或有大小上限的 ext4 磁盘。普通用户运行的 Linux Worker 需要可用的 `/dev/fuse`、`mke2fs`、`fuse2fs` 和 `fusermount3`。macOS 使用限容稀疏磁盘。MicroVM 在单独的 ext4 盘上展开缓存。Worker 的增量 Stage 缓存默认共用 16 GiB，可通过 `BASALT_STAGE_CACHE_BYTES` 调整，Worker 每小时清理空闲满七天的作用域。

### 预热池和模板认领

在控制面的 JSON 配置加入模板及预热目标。每个模板指定版本和普通会话规格，`ttl_seconds` 指定认领后的最长使用时间。修改版本或规格并重启控制面后，调度器会逐步替换旧实例。预热实例占用节点上实际的 CPU 和内存配额，请为其他作业留出余量。

```json
{
  "templates": {
    "python": {
      "version": "2026-12-01",
      "ttl_seconds": 900,
      "spec": {"driver": "microvm", "kind": "session", "storage": "nfs", "cpus": 1, "memory_mib": 768, "disk_gib": 3}
    }
  },
  "warm_pools": {"python-ready": {"template": "python", "replicas": 2}}
}
```

```sh
api=https://sandbox.internal.example:8443/v1
curl --cacert ca.pem -H "Authorization: Bearer $SANDBOX_TOKEN" \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: build-732' \
  -d '{"template":"python","workspace_id":"repo-732"}' "$api/sandboxclaims"
curl --cacert ca.pem -H "Authorization: Bearer $SANDBOX_TOKEN" \
  -X DELETE "$api/sandboxclaims/$id"
```

认领需有 `manage` 权限，并计入租户及用户并发配额。响应的 `X-Basalt-Claim` 为 `warm` 或 `cold`。已就绪的实例返回 HTTP 200，排队中的冷启动返回 202，可轮询响应的 `Location`。同一所有者用相同幂等键重试会获得同一实例。分配前使用内部身份，认领时才绑定该用户的工作区和凭据。Firecracker 若需装载新的凭据信任链，会重启该 VM。主动释放、到达 TTL 或空闲过期后，会回收已使用实例并通过新实例补足预热数。

### 部署两个节点

1. 在两台 Linux 节点按本页的离线安装步骤配置 KVM、cgroup v2 和相同的远程存储。相同的存储配置名须指向同一卷。在参与接续的节点安装相同架构、内核摘要和模板版本。需要项目文件同步时使用包含当前 `basalt-guest` 的模板。
2. 为控制服务提供一个可建表的 PostgreSQL 数据库或专用 schema。连接串通过 `BASALT_DATABASE_URL` 提供，可用 `search_path` 选定已创建的 schema。Server 启动时创建 `lksb_` 前缀的表，同一数据库 schema 同时运行一个 Server。JuiceFS 的卷元数据由其自己的配置管理。
3. 准备集群 CA 和服务证书。Server 证书的 DNS SAN 包含 `basalt-server` 及业务客户端使用的域名。每台 Worker 使用各自的密钥，证书 DNS SAN 为配置中的节点 ID。两类证书都需要 TLS 服务端和客户端用途。放行客户端到 Server、Server 与 Worker 双向管理流量，以及计算节点到存储的连接。
4. 为试点用户生成随机 Bearer 凭证，把摘要写入 Server 配置。客户端保管原始凭证。可使用下列命令生成一组，仅把第二条命令输出的 SHA-256 十六进制值写入配置键。

```sh
export SANDBOX_TOKEN="$(openssl rand -hex 32)"
printf '%s' "$SANDBOX_TOKEN" | openssl dgst -sha256
```

Server 配置示例。将摘要占位符替换为 64 位小写十六进制值。普通业务凭证可按需授予 `read`、`execute`、`manage`。集群运维凭证可额外授予 `nodes` 以查询节点与容量。

```json
{
  "listen": ":8443",
  "tls": {"ca": "/etc/lksb/ca.pem", "cert": "/etc/lksb/server.pem", "key": "/etc/lksb/server.key"},
  "workers": {"node-a": "https://10.10.0.21:9443", "node-b": "https://10.10.0.22:9443"},
  "credentials": {
    "替换为凭证摘要": {"tenant": "engineering", "owner": "alice", "permissions": ["read", "execute", "manage"]}
  },
  "limits": {"per_user": 4, "per_tenant": 16, "queue": 128, "idle_seconds": 1800}
}
```

企业身份网关也可以通过 `identity_proxies` 数组登记其专用客户端证书 DNS 名称。网关验证企业用户后，覆盖并发送 `X-Basalt-Tenant`、`X-Basalt-Owner` 和以空格分隔的 `X-Basalt-Permissions`。Server 仅对通过集群 CA 验证且匹配已登记网关身份的连接采信这些声明。普通 Bearer 请求的归属取自服务端凭证映射。租户和用户标识沿用工作区的字符规则。

每台 Worker 单独配置。下面给出 node-a 的配置，node-b 修改节点 ID 和证书路径。CPU 和内存表示本节点供沙箱预留的总预算，给宿主操作系统留出余量。`start_slots` 单独限制同时建盘和引导的数量。

```json
{
  "id": "node-a", "listen": ":9443", "server": "https://sandbox.internal.example:8443",
  "tls": {"ca": "/etc/lksb/ca.pem", "cert": "/etc/lksb/node-a.pem", "key": "/etc/lksb/node-a.key"},
  "cpus": 8, "memory_mib": 16384, "start_slots": 2
}
```

```sh
# 控制主机，以可读证书和数据库凭证的服务账号运行
basalt server --config /etc/lksb/server.json
# 每台 KVM 节点，以 root 运行
sudo basalt worker --config /etc/lksb/worker.json
```

用 systemd 管理 Worker 时，设置 `KillMode=process` 可让现有 VM 的独立 supervisor 在滚动重启 Worker 时继续运行。变更节点名单后重启 Server，已运行的任务继续由节点托管。Worker 每 5 秒登记一次状态，最后一次心跳超过 20 秒后停止派单。节点恢复时，Server 按持久化的任务归属与实际磁盘状态对账。异常退出留下的 `recovery` 沿用本页的原写入者和磁盘核查流程。

本地开发使用已登记的共享 PostgreSQL，执行 `local-pg guard basalt-sandbox` 后再运行服务。

```sh
local-pg guard basalt-sandbox
eval "$(local-pg env basalt-sandbox --target host --format shell)"
export BASALT_DATABASE_URL="$LOCAL_PG_DSN"
```

### API 和远程 MCP

```sh
base=https://sandbox.internal.example:8443/v1/sandboxes
curl --cacert ca.pem -H "Authorization: Bearer $SANDBOX_TOKEN" \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: conversation-732' \
  -d '{"storage":"nfs","kind":"session","workspace_id":"repo-732"}' "$base"
```

响应返回稳定的 `id`，可按 `Location` 轮询。创建和生命周期请求返回 HTTP 202。相同用户用同一幂等键和相同规格重试将获得原 ID，改变规格会返回 409。独立会话可省略 `workspace_id`。工作区名在租户和所有者范围内解析。

| 接口 | 用途 |
| --- | --- |
| `POST /v1/sandboxes` | 提交 `session`、`job` 或 Pipeline 使用的 `stage`，请求头提供 `Idempotency-Key`。可指定 `driver`、`image`、`network`、`cpus`、`memory_mib`、`disk_gib`、`arch` 和阶段用的 `working_dir`。仅容器支持分数 CPU。 |
| `GET /v1/sandboxes/{id}` | 查询状态、节点、启动耗时和作业结果。列表 `GET /v1/sandboxes` 仅返回当前所有者的资源，每页最多 100 条，用 `?after=上一页末尾ID` 翻页。 |
| `POST /v1/sandboxes/{id}/call` | 在运行中的会话上调用工具，例如 `{"op":"exec","args":["ls","-A"]}`。二进制读写分别使用 `read`、`write` 和相对工作区的 `path`，JSON 中的 `data` 为 Base64。 |
| `POST /v1/sandboxes/{id}/install` | 在开启 `writable_root` 与 `allow_package_install` 的 microVM 会话中安装软件包，需要 `manage` 权限。请求示例 `{"packages":["curl"]}`。 |
| `OPTIONS / PUT / POST / GET /v1/sandboxes/{id}/stage` | 远程 Pipeline 自动协商增量同步。上传和下载包含完整路径清单及接收端缺少的 SHA-256 文件内容，保留删除、权限和符号链接。worker 的缓存按租户、用户、工作区隔离，按任务的 `disk_gib` 清理较早的内容。旧版本继续使用全量 tar。执行使用单次 POST，连接丢失后命令不会自动重放。 |
| `/v1/sandboxes/{id}/mcp` | MCP 客户端使用 Streamable HTTP 传输并携带同一身份凭证。提供与本地一致的工具，包括已绑定工作区的保存和同步。 |
| `POST /v1/sandboxes/{id}/stop`、`/start` | 会话停机时等待在途调用和刷盘。启动时选择兼容节点，从原磁盘冷启动；会话中的文件和已安装依赖随盘恢复。 |
| `DELETE /v1/sandboxes/{id}` | 回收该沙箱和临时系统盘，清除保留的作业输出。创建幂等记录继续可查。容器和原生会话等待私有快照及持有本地副本的节点确认清理。节点离线会延迟完成。显式删除会等待在途调用结束，直接回收私有快照。普通停机遇到上传失败时仍保留待同步的工作区。已发布的项目修订保存在独立的工作区中。 |
| `GET /v1/nodes` | 使用 `nodes` 权限查询注册节点、心跳、启动槽位、可分配资源、宿主可用内存及运行 ID。 |

短作业提交示例为 `{"kind":"job","storage":"nfs","args":["python3","-c","print(42)"],"timeout_seconds":30}`，需要 `manage` 和 `execute` 权限。Server 在回收 VM 和临时盘前记录退出码、超时标志和有界标准输出。状态为 `completed` 时读取 `result`，用 `exit_code`、`timed_out` 或 `error` 判断执行结果。命令发出后若结果丢失，响应包含 `outcome_unknown: true`。重新提交有副作用的命令由调用方决定。

控制面提供 `GET /healthz` 进程探针、`GET /readyz` 数据库就绪探针，以及需要 `nodes` 权限的 `GET /metrics`。审核日志记录调用身份、沙箱 ID、操作和执行状态。暖池成员开始绑定工作区后只属于本次 Claim，绑定失败会回收成员并在收到清理回执后以原 Claim ID 冷启动。

也可以直接使用仓库中的 [Python 和 TypeScript SDK](../sdk/README.md)，连接相同的 HTTPS 控制面。

并发配额计入排队、启动、运行和等待确认停机的任务。租户或用户达到上限，或等待队列已满，返回 HTTP 429 和 `Retry-After`。有准入名额而缺少计算容量的任务保留为 `queued`。调度按租户轮转，同一租户先处理已等待且资源匹配的请求。同一沙箱的工具调用串行，多个沙箱可并行。会话默认空闲 1800 秒后停机，`idle_seconds: -1` 可关闭空闲停机。API 显示 `unknown` 时保留原节点预留，重新收到心跳后核对状态。

### 沙箱与容器运行时路线图

长期架构定位、各阶段目标和当前实施顺序分别见 [ADR-0001](../docs/adr/0001-cloud-native-and-ai-sandbox-substrate.md)、[Phase 2–4 路线图](../docs/specs/2026-12-02-phase2-to-phase4-roadmap-design.md)和 [Phase 2 实施与验收](../docs/plans/2026-12-02-phase2-implementation.md)。

| 阶段 | AI 沙箱 | 通用运行时 | 验收 |
| --- | --- | --- | --- |
| 首版，共用 Linux 基线 | 可写 OCI 根盘、受控软件包安装、会话持久化，提供 Python/TypeScript 客户端 | 新建经典容器默认使用用户与 IPC 命名空间、seccomp 白名单、能力清零和进程上限。container 沙箱在 XFS 上执行硬磁盘配额 | 从公共 CLI 创建、执行、停启和恢复，在第二个实例检查隔离。记录两个镜像在四种启动场景下的 P50、P95 和失败数 |
| 第二阶段 | Linux 容器与 Firecracker 的异步进程、PTY 重连及认证 Preview，支持仅 Bearer 的浏览器部署 | 直接组合 OCI 多层，经典容器接入服务策略与交互终端，补齐远程 CLI 和 OpenAPI | 1 GiB 镜像已导入后首次创建至首条命令 P50 < 150 ms，同时报告全冷耗时与物化字节。两个 SDK 在双后端重连原进程，Preview 按归属隔离 |
| 第三阶段 | 扩展现有预热模板认领，增加 Firecracker 内存与磁盘的一致暂停、恢复。按缺页和恢复耗时评估 UFFD | 为经典常驻服务增加非 root 管理路径。通过 OCI bundle、containerd shim、CRI 和 CNI 对接 Kubernetes，评估按需镜像后端 | 恢复 Python 进程内变量，以首条命令完成作为延迟终点。Kubernetes Pod 完成创建、网络配置、退出和资源回收。远端大镜像记录首次可用前读取的字节 |
| 第四阶段 | 事件驱动调度、分区故障恢复、指标审计和按租户计量，再评估 GPU 调度 | 验证 Podman 与 BuildKit 互操作，将 Apple Silicon 虚拟机原型接入发布版 | 用真实构建、控制面故障切换及 macOS OCI 工作负载分别验收 |

### Linux 启动延迟基线

2026-12-01 在同一台 3 vCPU、约 4 GiB 的 Linux arm64 节点上，通过本地 CLI 顺序运行测试。宿主内核为 6.8.0-151-generic，Firecracker 为 v1.18.0。两种后端均配置 1 vCPU 和 256 MiB。microVM 使用 3 GiB 可写系统盘和另一台存储节点上的 NFSv4，NFS 流量经过 SSH 转发。container 使用节点本地 ext4。该组采用默认只读 OCI 根，XFS 硬配额另行验收。每种镜像和后端组合运行 50 轮，每轮独占一个镜像仓库。计时终点是首个成功退出的 `/bin/sh -c 'exit 0'`。以下单位为毫秒，每格为 P50 / P95，800 次观测中失败 0 次。

| 后端 | 离线归档 | 首次导入、创建并执行 | 镜像已缓存，新建并执行 | 停机后从盘启动并执行 | 运行中再次执行 |
| --- | --- | ---: | ---: | ---: | ---: |
| container | 小镜像 | 26.3 / 69.0 | 17.2 / 58.1 | 14.1 / 30.1 | 9.6 / 25.3 |
| container | 1 GiB 镜像 | 1,588.5 / 1,726.2 | 16.3 / 17.7 | 13.2 / 14.4 | 9.0 / 10.0 |
| microvm | 小镜像 | 5,433.6 / 5,582.8 | 5,413.5 / 5,692.2 | 1,988.5 / 2,012.3 | 60.0 / 76.8 |
| microvm | 1 GiB 镜像 | 7,493.8 / 8,091.2 | 5,616.4 / 6,268.3 | 1,989.8 / 2,021.7 | 68.2 / 77.6 |

小镜像是含 BusyBox 的 1,925,120 字节 tar。大镜像使用相同工具，另外包含一个 1 GiB 的普通零填充文件，压缩后归档为 5,748,382 字节。测试计入解包和物化时间；公网拉取、调度排队、内存快照恢复和预热池命中率需独立测量。操作系统页缓存按正常方式工作。离线归档的 SHA-256 分别为 `afcb3e25f5808fad94474c13d055e8ee5bc32559efefc768081bad2e6ed1e6d7` 和 `77964a62c11013378e9ce88d559b7eb08159b97040af9b1448e3f1bdac0a32a1`。

使用同一镜像及资源配置复测，每轮记录导入、驱动创建、启动和执行的耗时。见[基准脚本](tests/startup_latency.py)和[逐轮原始数据](tests/benchmarks/2026-12-01-linux-arm64.jsonl)。

```sh
python3 sandbox/tests/startup_latency.py --driver container --archive "$ARCHIVE" \
  --sha256 "$ARCHIVE_SHA256" --iterations 50 --create-flag=--cpus=1 --create-flag=--memory=256
```

同一 KVM 节点另行通过 HTTPS 控制面验证了预热池。两个模板使用相同的小镜像、1 vCPU、256 MiB 和 3 GiB 系统盘，一个模板维持一台待认领实例。各认领 5 次，运行 `/bin/sh -c 'printf ready'`，然后释放实例。预热组在待认领实例就绪后发起请求，计时包含控制面及 worker 的往返，身份未绑定外部工作区或凭据。五次样本的 P95 为该组最大值。

| Firecracker 集群路径（毫秒，P50 / P95） | 冷认领 | 已就绪实例命中 |
| --- | ---: | ---: |
| 提交至实例可执行 | 5,661.4 / 9,042.7 | 45.2 / 57.5 |
| 提交至首条命令完成 | 5,937.4 / 9,331.5 | 344.6 / 352.1 |

### 容量试点

2026-12-01 在 macOS 26.6.2 arm64 上，用同机 HTTPS 控制面、Seatbelt Worker 和共享 PostgreSQL 分别执行 5 次冷认领和 5 次预热认领。两组使用相同的 1 CPU、768 MiB 调度规格，测试命令为 `sh -c 'printf ready'`。本次工作负载未绑定工作区或凭据。

| 客户端耗时 | 冷认领 P50 / P95 | 预热认领 P50 / P95 |
| --- | --- | --- |
| POST 响应 | 13.6 / 15.9 ms（202） | 25.5 / 63.3 ms（200） |
| 从 POST 到可执行 | 3401.1 / 5383.4 ms | 25.5 / 63.3 ms |
| 就绪后执行一次命令 | 39.0 / 43.0 ms | 41.4 / 126.5 ms |
| 从 POST 到首次命令完成 | 3441.8 / 5422.2 ms | 65.5 / 189.8 ms |

缓存验收用两个独立的 Pipeline 运行。第一步执行 `npm cache add` 后删除源 tarball，第二步只挂只读缓存，运行 `npm ci --offline` 并检查安装后的模块。第二次完整 Pipeline 在该 Mac 上耗时 315 ms（npm 报告 157 ms），在 Linux arm64 Lima 容器上耗时 287 ms（npm 报告 48 ms）。两个独立的 1 vCPU、256 MiB Firecracker VM 验证了相同锁文件对应的写入、命中和只读挂载。同一测试通过远程 `--server` 在 ext4 Linux Worker 上执行时，两个阶段沿用 3 GiB 传输预算，只读缓存中的包在 71 ms 内完成离线安装。

从仓库根目录可以复测上述原生 Worker 和 npm 安装。测试会建立临时工作目录，认领测试使用 `basalt-sandbox` 共享数据库中的隔离 schema。

```sh
go build -o /tmp/basalt-claims ./cmd/basalt
python3 sandbox/tests/warmpool-native.py /tmp/basalt-claims sandbox/bin/basalt-sandbox-darwin-arm64 --samples 5
python3 sandbox/tests/cache-e2e.py /tmp/basalt-claims --driver native --bundle sandbox/bin/basalt-sandbox-darwin-arm64
```

在实际部署上，用试点凭证运行下面的脚本。它逐档并发创建会话，等待可运行的 VM，经过真实工具入口测试 4 MiB 写入和刷盘，输出同时运行数、排队数、拒绝数、启动阶段 P95 和样本量。每档结束后删除本档创建的测试沙箱。拥有 `nodes` 权限的第一个试点凭证还会采集节点内存余量。

```sh
export BASALT_PILOT_TOKENS="$PILOT_TOKEN_A $PILOT_TOKEN_B"
python3 tests/cluster_capacity.py --url https://sandbox.internal.example:8443 \
  --ca ca.pem --storage nfs --levels 1,2,4 --rounds 3
```

仓库的 `tests/cluster-lima.py` 可针对前述两台 Lima/KVM 测试节点启动临时 Server 与 Worker，使用共享 PostgreSQL 的独立测试 schema，验证归属隔离、并发创建、管理网失联、跨机恢复和作业回收。从 `sandbox/` 执行下列命令，按节点架构设置 `GOARCH`。传入 `--container-node`、`--native-bundle` 和包含 Alpine 的 `--image-cache` 可同时验证无 KVM 容器节点和 macOS Worker。

```sh
go build -o bin/native/cluster-server ../cmd/basalt
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/cluster-worker ../cmd/basalt
python3 tests/cluster-lima.py --server-bin ./bin/native/cluster-server --worker-bin ./bin/cluster-worker \
  basalt-sandbox-a basalt-sandbox-b
```
