# M12 设计:`--privileged` 启用容器内运行 basalt(嵌套)

日期:2026-06-11
状态:已批准设计,待写实现 plan

## 背景

一次手动验证(spike)确认:**basalt 容器内再跑 basalt 在大多数路径上已经可用**。原因是 basalt 的容器不丢 capability、不用 user namespace(clone 只加 UTS/PID/NS/NET),容器进程是真·root + 全 caps —— 真正 Docker-in-Docker 最难的"内层无权限做 mount/mknod/netlink"那一关被直接绕过。

spike 实测(外层用宿主 rootfs):
- namespace + mount + /proc + /dev 嵌套 → 通(`NESTED_OK`)
- 内层 bridge 网络(套娃建 basalt0 + veth + iptables)→ 通
- 内层 `--image`(overlay 挂载 + pivot_root 嵌套)→ 通
- 内层 `--memory`(cgroup 写入)→ 通

**唯一缺口**:当外层用 `--image`(pivot 过)运行时,新 rootfs 里 `/sys` 是 sysfs,但 **`/sys/fs/cgroup` 是空的(没挂 cgroup2)**。这种容器里内层 basalt 的 `--memory/--cpu` 会失败(建不了 cgroup)。其余(overlay 套娃、网络、/proc、/dev)都正常。

宿主 rootfs 态之所以全通,是因为它直接继承宿主的 `/sys/fs/cgroup`(cgroup2 rw、无 cgroupns 隔离)。

## 目标与非目标

**目标(两步走 / 最小可用)**
- 加 `run --privileged` 开关;开启时在容器内补挂 `cgroup2`,使 image 态外层也能承载使用 cgroup 的内层 basalt。
- 提供可复现的真 e2e:构建一个含 basalt 的镜像,外层 `--image <basalt> --privileged` 运行,内层成功跑 `basalt run --memory ...`(并验证内层 `--image` = overlay-on-overlay)。

**非目标(→ M13)**
- `CLONE_NEWCGROUP`(cgroup namespace 隔离)。
- 把内层 cgroup 子树委派挂到外层 cgroup 之下做嵌套记账/隔离。M12 接受内层在共享宿主 cgroup 树里创建**兄弟**目录(能跑,但记账不隔离)。
- 任何 capability 收紧 / seccomp / userns(basalt 现状即全特权,本里程碑不改安全模型)。

## 设计

### 1. `--privileged` flag 与 spec 字段
- `cmd/run.go`:加 `--privileged` bool flag(默认 false)。
- `runtime.ContainerSpec`:加 `Privileged bool`。
- 流水线 stage **不**暴露此开关(YAGNI;需要时单独提)。

### 2. parent → child 透传
`internal/runtime/parent.go` 的 `buildInitCommand`:当 `spec.Privileged` 为真时,向子进程 env 追加 `BASALT_PRIVILEGED=1`(与现有 `BASALT_ROOTFS`/`BASALT_WORKDIR` 等同套机制)。`mergeEnv` 已会剥离 `BASALT_` 前缀,故不会泄漏进容器用户环境。

### 3. 容器内挂 cgroup2(InitMain)
`internal/runtime/init.go`:在 pivot_root + 挂 `/proc`、`/sys` **之后**,若 `os.Getenv("BASALT_PRIVILEGED") == "1"`:
1. `os.MkdirAll("/sys/fs/cgroup", 0755)`(镜像里通常已存在,确保万一)。
2. 若 `/sys/fs/cgroup` 尚未是 cgroup2 挂载,则 `syscall.Mount("cgroup2", "/sys/fs/cgroup", "cgroup2", 0, "")`。**幂等**:已是 cgroup2(宿主 rootfs 态本就继承)则跳过,避免重复挂载报错。
   - 幂等判断:读 `/proc/mounts`(或 `/proc/self/mountinfo`)看 `/sys/fs/cgroup` 是否已是 `cgroup2`;是则跳过。
3. 失败给清晰错误(`mount cgroup2: %w`)。

挂载的是宿主统一层级根(无 cgroupns → 同一视图);内层 basalt 的 `cgroups.New` 会照常在 `/sys/fs/cgroup/basalt/<id>` 建子目录(与 spike 宿主 rootfs 态同机制,已验证可写)。

### 4. e2e 用的 basalt 镜像
新增 `examples/basalt-in-basalt/`(或一个 build 脚本),产出一个可 `image import` 的 rootfs tar,内含:
- `basalt` 二进制(VM 内 `go build` 的 linux/arm64)。
- 一个最小 shell(busybox)与必要 `/bin`。
- **烤入一个极小内层镜像**(如 busybox),预置到镜像 rootfs 的 `/var/lib/basalt/images` + `layers`,使内层 `--image busybox` 可跑(真 overlay-on-overlay)。

> 注:此镜像仅供 e2e 演示;构建细节(如何打 tar、如何预置内层镜像)留给 plan。若预置内层镜像过重,plan 可退化为"内层不带 `--image`(跑在外层镜像 rootfs 上)+ `--memory`",仍覆盖 image 态外层 + cgroup2 挂载 + 内层 cgroup 这条主链;overlay-on-overlay 已由 spike 的"宿主态外层 + 内层 `--image`"间接证明。

## 测试策略

均在 Lima VM、需 root 的走 e2e(见项目记忆 lima-env)。

**单元(免 root)**
- `--privileged` → `spec.Privileged` 透传;`buildInitCommand` 在 privileged 时 env 含 `BASALT_PRIVILEGED=1`,否则不含(mirror 现有 env 测试)。

**e2e(root)**
1. 构建并 `image import` basalt 镜像。
2. **正向**:`sudo basalt run --image basalt:dev --privileged -- basalt run --network none --memory 32m -- echo NESTED_OK` → 打印 `NESTED_OK`;`/sys/fs/cgroup` 在外层内可见 cgroup2;内层 cgroup 目录被创建。
3. **overlay-on-overlay**(若镜像预置了内层 busybox):内层 `--image busybox` 跑通。
4. **负向**:同命令去掉 `--privileged` → 内层 `--memory` 因 `/sys/fs/cgroup` 无 cgroup2 而失败,证明 flag 正是解锁项。
5. **回归**:普通 `run`(无 `--privileged`)行为不变;宿主 rootfs 态嵌套仍可用(幂等跳过重复挂载)。

## 影响面与风险

- 改动集中在 `cmd/run.go`、`internal/runtime/parent.go`、`internal/runtime/init.go`,加一个 example/构建脚本。
- **安全**:`--privileged` 把宿主 cgroup2 层级 rw 挂进容器,容器可操作宿主 cgroup —— privileged 的预期代价,文档写明。默认关闭。
- 幂等挂载若判断不当可能在宿主 rootfs 态重复挂 cgroup2 报错;用 `/proc/mounts` 检测规避,并有回归测试覆盖。
- M12 不做 cgroupns/委派 → 内层 cgroup 是宿主树兄弟目录;多层嵌套或并发时 id 理论可碰撞(随机 12-hex,概率极低),记账不隔离。记为 M13 范围。

## 已知局限(记入项目记忆)
- 内层 cgroup 不隔离(无 cgroupns/委派),写宿主统一树。
- `--privileged` 目前只补挂 cgroup2;若未来内层还需别的 `/sys` 子系统再扩。
- e2e 镜像需在 VM 内构建(linux/arm64),跨架构不通用。
