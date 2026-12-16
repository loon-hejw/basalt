# Firecracker 启动与沙箱分叉

## 从同一个环境并行试验

`container`、`native` 和 `microvm` 的会话均支持 `sandbox fork`。父沙箱已有的工作区草稿、安装在工作区的依赖、home 目录、沙箱策略和存储配置会传给每个子沙箱。子沙箱有独立 ID 和可写目录。以下命令在 Linux 容器中准备环境，分叉三个会话，把选中的结果合回父草稿。

```sh
sb() { basalt sandbox --driver container "$@"; }
parent=$(sb create --workspace compiler --tenant acme --owner alice)
sb exec "$parent" -- sh -c 'echo initial > solution.txt'
children=$(sb fork --count 3 "$parent")
winner=$(printf '%s\n' "$children" | head -n 1)
sb exec "$winner" -- sh -c 'echo tested > solution.txt'
sb merge "$winner"
sb workspace save "$parent"
```

macOS 使用 `--driver native`。Firecracker 管理命令以 root 身份运行，创建时通过 `--storage` 选择系统盘。默认创建一个子会话，每批可以指定 1–32 个。CLI 返回时所有子会话均已就绪，`sandbox inspect CHILD` 的 `parent_id` 指向直接父会话。子会话可以继续分叉。本地对已停止的父会话执行 fork，完成后父会话仍为停止状态。

每批分叉在任务锁内创建一个不可变的合并基线。进程后端优先用文件系统克隆复制工作区和 home，其他文件系统使用普通副本。Firecracker 会等待正在执行的工具结束，导出基线，正常停止客机，将系统盘及可选 OCI 镜像盘复制给子沙箱，然后恢复原先运行的父沙箱并启动子沙箱。新进程从持久化的环境启动，运行中的进程和内存只属于原会话。

`merge CHILD` 比较分叉时的文件、子沙箱当前草稿和父沙箱当前草稿。父沙箱必须运行。两边各改不同文件时会合并两边内容。同一路径有冲突时返回 `status=conflict`、冲突路径和 CLI 退出码 2，双方草稿全部保留。在子沙箱调整草稿后可重新提交。父沙箱保留自己的 `.venv`、`node_modules`、`.git`、`__pycache__`、home 和系统盘。共享项目由父沙箱显式执行 `workspace save` 发布。

集群客户端向 `POST /v1/sandboxes/{id}/fork` 发送 `{"count":3}` 和 `Idempotency-Key`。控制器在同一事务中预留同租户、同用户和原 Worker 的配额，返回 HTTP 202 及 `children` 数组。使用相同的键和参数重试会取得相同的 ID。可通过 `GET /v1/sandboxes/{id}` 轮询子沙箱从 `forking` 到 `running`。对已选子会话调用 `POST /v1/sandboxes/{id}/merge`，成功返回 200，冲突返回 409。两项操作都要求 manage 和 execute 权限。已冷迁移到其他 Worker 的子会话，通过受认证的 Worker 连接完成三路合并。

## PID 1 模板

新模板把 `/sbin/init` 指向 `/usr/local/bin/basalt-guest`，配置样例的 `guest_init` 为 `true`。启动时 PID 1 挂载 proc、sysfs、devtmpfs、devpts、tmpfs 和 cgroup v2，启动 loopback，派生 VSOCK 服务并回收孤儿进程。关闭时服务先确认同步，PID 1 终止剩余进程并回收，最后同步和只读重挂系统盘。ARM64 使用 PSCI 关机，x86_64 使用内核 `reboot=k` 触发 Firecracker 的键盘控制器复位。架构的电源管理行为见 [Firecracker FAQ](https://github.com/firecracker-microvm/firecracker/blob/main/FAQ.md#how-can-i-gracefully-reboot-the-guest-how-can-i-gracefully-poweroff-the-guest)。

逐步升级时，为新生成的模板指定新的 `template_version` 并设置 `guest_init: true`。任务创建时会持久化该标记。旧任务和未标记的旧配置沿用原模板自己的 init。安装脚本生成版本化的发布目录及配置样例，由管理员切换现有部署的配置。

## 实测

在 Apple Silicon 上的 ARM64 Lima 节点中，使用 Firecracker 1.18.0、同一个 kernel、1 vCPU、256 MiB RAM 和 2 GiB 可写盘，每个模板启动 5 次。计时从创建 VMM 进程到第一次成功的 VSOCK health，使用本地磁盘副本和宿主页缓存。P95 为这 5 次中的最大值。完整 CLI 创建还包括系统盘复制、扩容和 jailer 启动。

| 指标 | 旧 systemd 模板 | 新 PID 1 模板 |
| --- | ---: | ---: |
| 启动到 health，中位数 | 7.157 秒 | 1.378 秒 |
| 启动到 health，P95 | 8.245 秒 | 1.424 秒 |
| ext4 逻辑字节 | 2,147,483,648 | 571,695,104 |
| 相同 sparse copy 后的实际占用 | 717.55 MiB | 520.07 MiB |
| gzip -1 字节 | 236,855,931 | 157,720,709 |

在同一 KVM 节点运行最新 CLI 和 guest 时，显式策略成功启动，命令以 UID 1000 执行。测试屏蔽了 `/etc/passwd` 的内容，拒绝文件 RPC 读取 `/workspace/.venv/pyvenv.cfg`，核对了 `pids.max=12`、每个输出流最多 48 字节和 2 秒超时（实测 2.03 秒）。临时凭据绑定到发起 sudo 的本机用户，guest 仅获得 `BASALT_SECRET_TEST_TOKEN` 占位符及只读 CA 信任文件。宿主测试进程使用 `umask 077`，验证了非 root 调用者能访问自己的工具套接字。重复冷启动还验证了孤儿进程回收、工作区持久化和正常关机。旧配置在新版 CLI 下也完成了创建、执行和关闭。

同一组 CLI 契约验证了三个分叉各自运行 pip、继承已有依赖和 home、并行修改、成功合并、拒绝冲突和清理。三个子会话全部就绪的单次耗时，macOS Seatbelt 为 0.40–0.44 秒，Linux 容器为 0.19 秒。Firecracker 使用回环 NFSv4.2、root squash 和稀疏磁盘，未绑定工作区的一轮为 10.88 秒；绑定工作区的一轮在 6.46 秒写完三个子盘，8.02 秒恢复父会话并发布子盘，12.78 秒全部就绪。文件数量、底层文件系统克隆能力和 VM 启动耗时都会影响这些数字。

```sh
python3 tests/sandbox-fork.py ./basalt native
python3 tests/sandbox-fork.py ./basalt container --workspace test-project
sudo python3 tests/sandbox-fork.py ./basalt microvm --storage nfs
sudo python3 sandbox/tests/microvm-boot.py --kernel /opt/basalt-sandbox/kernel \
    --candidate /path/to/new.ext4 --baseline /path/to/old.ext4
```
