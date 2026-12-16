# macOS 上的 Linux OCI 沙箱

2026 年 12 月 1 日。已完成两条 Virtualization.framework 路线的 Apple Silicon 原型验证。

## 决策

保留 Seatbelt 原生后端供现有 macOS 工作负载使用。需要运行 Linux OCI 或强制限制 vCPU、内存时，下一阶段优先将 Go vz 接入 `microvm` 后端。已用现有 Linux 内核、工作负载镜像构建器和 guest 完成启动、命令、文件读写及断电后的持久性验证。发布 CLI 仍只在 Linux 提供 `--driver microvm`。

Apple 的 `container` 适合作为兼容性参照。它已经提供 OCI 解包、快照、资源限制和单容器虚拟机。若把它用作运行时，需要在用户会话注册 XPC 服务并接入其 `vminitd`、镜像存储和生命周期接口。Go vz 可以直接复用 basalt 已有的 vsock RPC、只读 OCI 盘与沙箱身份。现有苹果原生包中的 macOS 工具链仍服务于 Seatbelt 工作负载。[Apple Container 技术概览](https://github.com/apple/container/blob/1.7.1/docs/technical-overview.md) [Apple Containerization 0.54.0](https://github.com/apple/containerization/tree/0.54.0) [Go vz v3.8.0](https://github.com/Code-Hex/vz/tree/v3.8.0)

## 实测

主机为 Apple M3 Pro、36 GiB RAM、macOS 26.6.2（25G83），使用 Command Line Tools 和 Go 1.25.6。两组使用同一份本地 Alpine 3.24.4 OCI 归档及项目的 ARM64 kernel。两侧校验的 Linux/arm64 manifest 均为 `sha256:1829893486be257df5049ab3b7fc95afbd0fc09d89803cbc580bda1ba5386b29`，kernel SHA-256 为 `26e902eac6afa7ccb53ae42d1f27417751578618a5ccf6ee0ade3bb660ad0398`。启动时关闭网络，资源设置为 2 vCPU、512 MiB，命令以 UID 1000 运行。

| 测量项（P50 / P95） | Go vz + basalt-guest | Apple container 1.7.1 |
| --- | ---: | ---: |
| 启动调用进程至读取 Alpine 版本 | 364 / 398 ms | 728 / 871 ms |
| 框架配置至 vsock 返回 `ready:oci` | 351 / 369 ms | Apple CLI 未暴露此事件 |
| 工作负载就绪后的新 VZ 虚拟机进程 RSS | 110.3 / 110.9 MiB | 340.3 / 348.5 MiB |
| APFS 克隆 1 GiB 可写系统盘 | 3 / 5 ms | 快照操作包含于 CLI 时间 |

每组顺序启动十个独立实例。OCI 内容已在磁盘，Apple 用户服务已就绪。计时从启动宿主子进程开始，到其 stdout 出现 `/etc/alpine-release` 内容为止。Go 探针另行计时预先克隆系统盘，Apple 耗时包含 CLI、服务调度及容器创建。RSS 来自工作负载就绪后 160 ms 的 `ps` 采样，只计此次启动产生的 `com.apple.Virtualization.VirtualMachine`，宿主 CLI 和共享服务未计入。分位数按最近秩计算，十次样本的 P95 即最大值。数据适用于该主机、热文件缓存和本地小镜像。

- Go vz 通过 virtio-blk 挂载扩至 1 GiB 的可写启动盘及约 9 MiB 的只读 OCI 盘。根文件系统直接启动 `basalt-guest` PID 1。通过 vsock 7000 执行 `exec`、`write`、`read` 和 `shutdown`，客机报告 2 个 CPU、495372 KiB MemTotal。十次实例均在刷盘应答后自主停机。另一次重用原盘启动，成功读回前次写入的文件。
- Apple 侧解包了已验证公证和签名的官方二进制，使用 Containerization 0.54.0 的公共 `vminit` 镜像和本地 OCI 归档。工作负载写入并读回 `/tmp`，其 cgroup v2 `cpu.max` 为 `200000 100000`，`memory.max` 为 `536870912`。客机整体可见 3 个 CPU 和 622764 KiB MemTotal，这两个数包含 Apple 运行时的资源。测试结束已停止用户服务。[Apple Container 1.7.1 发布包](https://github.com/apple/container/releases/tag/1.7.1)
- 模板需要在启动前扩展 ext4。只克隆压紧的约 545 MiB 模板时，非特权工作区写入返回 ENOSPC。ARM64 guest 的停止语义也很重要。原先使用 RESTART 时，即使 `syncfs` 已应答，VZ 在五秒后仍保持运行。改为 POWER_OFF 后，控制台记录系统盘以只读方式重新挂载，VZ 随后转入 Stopped。

## 复现

在仓库根目录执行以下命令。`STORE` 为已缓存该 Linux/arm64 Alpine 的 basalt 镜像库，`KERNEL` 为项目 ARM64 kernel，`BOOT` 为使用新版 PID 1 和 ARM64 POWER_OFF、离线扩好 ext4 的启动盘。探针使用一个新的可写克隆。访问 Virtualization.framework 的宿主进程需要虚拟化 entitlement，本次在本机进行 ad-hoc 签名，未使用开发者账户。[Apple 虚拟化 entitlement](https://developer.apple.com/documentation/bundleresources/entitlements/com.apple.security.virtualization)

```sh
work=$(mktemp -d /private/tmp/basalt-vz.XXXXXX)
oci=$(go run sandbox/tests/macos-vz-image.go "$STORE" alpine latest)
cp sandbox/tests/macos-vz-probe.go "$work/probe.go"
cp -c "$BOOT" "$work/root.ext4"
chmod u+w "$work/root.ext4"
(
  cd "$work"
  go mod init basalt-vz-probe
  go get github.com/Code-Hex/vz/v3@v3.8.0
  CGO_ENABLED=1 go build -o vz-probe probe.go
  /usr/bin/plutil -create xml1 entitlement.plist
  /usr/libexec/PlistBuddy -c 'Add :com.apple.security.virtualization bool true' entitlement.plist
  codesign --force --sign - --entitlements entitlement.plist vz-probe
  ./vz-probe "$KERNEL" "$work/root.ext4" "$oci" "$work/console.log"
  ./vz-probe -check-persisted "$KERNEL" "$work/root.ext4" "$oci" "$work/reopen.log"
)
```

Apple 对照使用官方签名包，在私有目录中通过 `pkgutil --expand-full` 解包。用 `pkgutil --check-signature` 和 `codesign --verify --strict` 检查发布包与二进制。临时服务使用显式的 `--app-root`、`--install-root` 和 `--log-root` 参数。1.7.1 的 `system start` 默认值使用用户 Application Support 目录。已有用户服务时应选择独立测试账号，避免与同名 launchd 服务混用。下面的 `container` 为解包的二进制，`PREFIX` 为包含 `bin`、`libexec` 的解包目录，`ALPINE_TAR` 为相同 OCI 归档。本次从公共仓库匿名取得对应的 vminit，使用本地 OCI 导入。[Apple 启动实现](https://github.com/apple/container/blob/1.7.1/Sources/ContainerCommands/System/SystemStart.swift)

```sh
container system start --app-root "$work/apple" --install-root "$PREFIX" \
  --log-root "$work/apple-logs" --disable-kernel-install
container image load -i "$ALPINE_TAR"
container system kernel set --binary "$KERNEL"
container run --rm --network none --cpus 2 --memory 512M --user 1000:1000 \
  docker.io/library/alpine:latest /bin/sh -c \
  'cat /etc/alpine-release; cat /sys/fs/cgroup/cpu.max /sys/fs/cgroup/memory.max'
container system stop
```

## 产品化边界

Go 探针验证了单机数据通道。产品驱动还需接入 supervisor 持久化状态与进程重连、模板/磁盘租约、快照和 fork 生命周期、宿主 egress 代理及策略能力报告。对于分发到其他 Mac 的可执行文件，需由发布流程验证签名公证、升级后的 entitlement 保留和受支持的 macOS 版本。无网络探针未覆盖 egress、并发调度、长时间内存压力或跨节点迁移。
