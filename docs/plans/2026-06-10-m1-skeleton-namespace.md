# basalt M1: 项目骨架 + re-exec 自举 + 基础 namespace Implementation Plan

**Goal:** 搭建 Lima Linux 开发环境与 Go 项目骨架，实现 re-exec 自举机制，让 `basalt run` 能在 PID/UTS/Mount namespace 隔离的环境中执行一个进程。

**Architecture:** 单一 Go 二进制。父进程用 `exec.Command("/proc/self/exe", "__init", ...)` 重新执行自己，通过 `SysProcAttr.Cloneflags` 带上 namespace flags 创建隔离环境；子进程检测到 `__init` argv 后进入容器初始化（设置 hostname、私有化挂载、挂载新 /proc），再 exec 用户命令成为容器内 PID 1。本里程碑暂不做 rootfs 切换（pivot_root 留给 M2），先用宿主 rootfs 验证 namespace 隔离本身。

**Tech Stack:** Go 1.25、Linux 内核 namespaces（CLONE_NEWUTS/NEWPID/NEWNS）、Lima（macOS 上的 Linux VM）、标准库 `os/exec`、`syscall`、`spf13/cobra`（CLI 框架）。

**运行约定：** 代码在 macOS 主机用编辑器修改（Lima 自动把宿主目录挂载进 VM）。所有 `go build` / `go test` / 运行 `basalt` 的命令都在 **Lima VM 内以 root** 执行。约定一个进入 VM 的快捷方式：`limactl shell basalt` 进入 VM，VM 内项目路径与宿主一致（`/Users/hejw/basalt`）。涉及 namespace 的命令需 `sudo`。

---

## File Structure

本里程碑创建的文件及职责：

| 文件 | 职责 |
|------|------|
| `lima-basalt.yaml` | Lima VM 配置（Ubuntu，挂载项目目录，预装 Go） |
| `go.mod` | Go module 定义 |
| `main.go` | 二进制入口，分流 `__init` 自举路径与正常 CLI 路径 |
| `cmd/root.go` | cobra 根命令定义 |
| `cmd/run.go` | `run` 子命令：解析参数、调父进程自举逻辑 |
| `internal/runtime/parent.go` | 父进程逻辑：构造 re-exec 命令、设置 Cloneflags、等待子进程 |
| `internal/runtime/init.go` | 子进程（容器内）初始化逻辑：hostname、挂载、exec 用户命令 |
| `internal/runtime/parent_test.go` | 父进程命令构造的单元测试（纯逻辑，跨平台可跑） |
| `internal/runtime/init_test.go` | init 参数解析的单元测试（纯逻辑） |

依赖方向：`main.go` → `cmd/` → `internal/runtime/`。`internal/runtime` 不依赖 cobra，只接收纯参数，便于单测。

---

## Task 1: 搭建 Lima Linux 开发环境

**Files:**
- Create: `lima-basalt.yaml`

本任务为环境搭建，不涉及 Go 代码，无 TDD 循环。所有后续任务的构建/测试都在此 VM 内进行。

- [ ] **Step 1: 安装 Lima**

在 **macOS 主机**执行：

```bash
brew install lima
```

验证：

```bash
limactl --version
```

Expected: 打印版本号（如 `limactl version 1.x.x`）。

- [ ] **Step 2: 写 Lima VM 配置文件**

Create `lima-basalt.yaml`（在宿主项目根目录 `/Users/hejw/basalt`）：

```yaml
# Lima VM for basalt development.
# Ubuntu provides cgroup v2 + overlayfs + iptables out of the box.
images:
  - location: "https://cloud-images.ubuntu.com/releases/24.04/release/ubuntu-24.04-server-cloudimg-arm64.img"
    arch: "aarch64"
  - location: "https://cloud-images.ubuntu.com/releases/24.04/release/ubuntu-24.04-server-cloudimg-amd64.img"
    arch: "x86_64"

cpus: 2
memory: "4GiB"
disk: "20GiB"

# Mount the project directory into the VM at the SAME path as the host,
# so file paths in commands match between host and VM.
mounts:
  - location: "/Users/hejw/basalt"
    writable: true

# Install Go and tools needed for namespace/cgroup/overlay/network work.
provision:
  - mode: system
    script: |
      #!/bin/bash
      set -eux
      apt-get update
      apt-get install -y golang-go iptables iproute2 util-linux
      # Ensure cgroup v2 is the unified hierarchy (Ubuntu 24.04 default).
      mount | grep cgroup2 || echo "WARNING: cgroup v2 not mounted"

probes:
  - script: |
      #!/bin/bash
      set -eux
      command -v go >/dev/null 2>&1 || exit 1
    hint: "Go was not installed by provisioning."
```

- [ ] **Step 3: 启动 VM**

在 **macOS 主机**执行：

```bash
limactl start --name=basalt lima-basalt.yaml --tty=false
```

Expected: 下载镜像 + 启动 + 运行 provision，最终输出 `READY`。首次启动较慢（下载镜像）。

- [ ] **Step 4: 验证 VM 内环境**

```bash
limactl shell basalt -- bash -lc 'go version && uname -a && ls /sys/fs/cgroup/cgroup.controllers && cat /Users/hejw/basalt/lima-basalt.yaml | head -1'
```

Expected:
- `go version go1.xx linux/...`
- `Linux ... `（确认是 Linux 内核）
- `/sys/fs/cgroup/cgroup.controllers` 文件存在（确认 cgroup v2）
- 能读到挂载进来的项目文件（确认共享挂载生效）

- [ ] **Step 5: 提交配置**

在主机执行：

```bash
git add lima-basalt.yaml
git commit -m "chore: add Lima Linux dev environment config"
```

---

## Task 2: Go 项目骨架与 cobra CLI 框架

**Files:**
- Create: `go.mod`
- Create: `main.go`
- Create: `cmd/root.go`

本任务建立可编译运行的骨架，验证 CLI 框架就绪。无业务逻辑，故无 TDD 循环（只验证能 build + 跑 help）。

- [ ] **Step 1: 初始化 go module**

在 **VM 内**（`limactl shell basalt`，cd 到 `/Users/hejw/basalt`）执行：

```bash
go mod init github.com/hejw/basalt
```

Expected: 生成 `go.mod`，内容含 `module github.com/hejw/basalt` 和 `go 1.xx`。

- [ ] **Step 2: 添加 cobra 依赖**

VM 内执行：

```bash
go get github.com/spf13/cobra@latest
```

Expected: `go.mod` 出现 `require github.com/spf13/cobra ...`，生成 `go.sum`。

- [ ] **Step 3: 写 cobra 根命令**

Create `cmd/root.go`:

```go
package cmd

import (
	"github.com/spf13/cobra"
)

// rootCmd is the base "basalt" command.
var rootCmd = &cobra.Command{
	Use:   "basalt",
	Short: "basalt - a mini container runtime built on Linux namespaces",
}

// Execute runs the root command. Called from main on the normal CLI path.
func Execute() error {
	return rootCmd.Execute()
}
```

- [ ] **Step 4: 写入口 main.go**

Create `main.go`:

```go
package main

import (
	"fmt"
	"os"

	"github.com/hejw/basalt/cmd"
)

func main() {
	if err := cmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
```

- [ ] **Step 5: 构建并验证**

VM 内执行：

```bash
go build -o basalt . && ./basalt --help
```

Expected: 编译成功，打印 basalt 的帮助信息（Usage / Available Commands）。

- [ ] **Step 6: 提交**

主机或 VM 内执行（git 在主机用更稳，但 VM 内也可）：

```bash
git add go.mod go.sum main.go cmd/root.go
git commit -m "feat: scaffold go project with cobra CLI"
```

---

## Task 3: 父进程 re-exec 命令构造（含单元测试）

**Files:**
- Create: `internal/runtime/parent.go`
- Test: `internal/runtime/parent_test.go`

本任务实现"构造 re-exec 命令"这一纯逻辑部分（不实际运行），用 TDD。命令构造逻辑跨平台可测，因此单测可在 macOS 主机或 VM 任意一处跑。

- [ ] **Step 1: 写失败的测试**

Create `internal/runtime/parent_test.go`:

```go
package runtime

import (
	"testing"
)

func TestBuildInitCommand(t *testing.T) {
	spec := ContainerSpec{
		Hostname: "box1",
		Args:     []string{"/bin/sh", "-c", "echo hi"},
	}

	cmd := buildInitCommand(spec)

	// First arg after the binary path must be the __init sentinel.
	if len(cmd.Args) < 2 {
		t.Fatalf("expected at least 2 args, got %v", cmd.Args)
	}
	if cmd.Args[0] != "/proc/self/exe" {
		t.Errorf("expected re-exec via /proc/self/exe, got %q", cmd.Args[0])
	}
	if cmd.Args[1] != "__init" {
		t.Errorf("expected __init sentinel as first arg, got %q", cmd.Args[1])
	}
}

func TestBuildInitCommandPassesUserArgs(t *testing.T) {
	spec := ContainerSpec{
		Hostname: "box1",
		Args:     []string{"/bin/echo", "hello"},
	}

	cmd := buildInitCommand(spec)

	// The user command must be passed through after the sentinel.
	joined := ""
	for _, a := range cmd.Args {
		joined += a + " "
	}
	if !contains(cmd.Args, "/bin/echo") || !contains(cmd.Args, "hello") {
		t.Errorf("user args not propagated, got %v", cmd.Args)
	}
	_ = joined
}

func contains(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}
```

- [ ] **Step 2: 运行测试确认失败**

VM 内执行：

```bash
go test ./internal/runtime/ -run TestBuildInitCommand -v
```

Expected: 编译失败 / FAIL，提示 `ContainerSpec` 和 `buildInitCommand` 未定义。

- [ ] **Step 3: 写最小实现**

Create `internal/runtime/parent.go`:

```go
package runtime

import (
	"os"
	"os/exec"
	"syscall"
)

// initSentinel is the hidden first argument that tells a re-exec'd process
// it is running as the in-container init, not as the normal CLI.
const initSentinel = "__init"

// ContainerSpec describes what to run inside the new namespaces.
type ContainerSpec struct {
	Hostname string
	Args     []string // user command + args, e.g. ["/bin/sh", "-c", "echo hi"]
}

// buildInitCommand constructs the command that re-executes this binary
// in a fresh set of namespaces. It does NOT start the process.
func buildInitCommand(spec ContainerSpec) *exec.Cmd {
	// Re-exec ourselves: /proc/self/exe __init <user args...>
	args := append([]string{initSentinel}, spec.Args...)
	cmd := exec.Command("/proc/self/exe", args...)

	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	// Pass the hostname to the child via an environment variable so the
	// __init path can read it without re-parsing argv.
	cmd.Env = append(os.Environ(), "BASALT_HOSTNAME="+spec.Hostname)

	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUTS | // hostname isolation
			syscall.CLONE_NEWPID | // PID isolation (child becomes PID 1)
			syscall.CLONE_NEWNS, // mount namespace isolation
	}

	return cmd
}
```

- [ ] **Step 4: 运行测试确认通过**

VM 内执行：

```bash
go test ./internal/runtime/ -run TestBuildInitCommand -v
```

Expected: PASS（两个测试都通过）。

- [ ] **Step 5: 提交**

```bash
git add internal/runtime/parent.go internal/runtime/parent_test.go
git commit -m "feat: build re-exec init command with namespace cloneflags"
```

---

## Task 4: 父进程运行入口与 Run 函数

**Files:**
- Modify: `internal/runtime/parent.go`

本任务给 `parent.go` 加一个公开的 `Run` 入口：构造命令并实际启动、等待。这部分真正 fork 子进程，需在 Linux 跑，故不写纯单测（行为在 Task 6 端到端验证）。

- [ ] **Step 1: 添加 Run 函数**

Modify `internal/runtime/parent.go`，在文件末尾追加：

```go
// Run launches the container: re-execs into new namespaces, waits for the
// in-container process to exit, and returns its exit error (if any).
func Run(spec ContainerSpec) error {
	cmd := buildInitCommand(spec)
	return cmd.Run()
}
```

- [ ] **Step 2: 构建确认无编译错误**

VM 内执行：

```bash
go build ./...
```

Expected: 无输出（编译通过）。

- [ ] **Step 3: 提交**

```bash
git add internal/runtime/parent.go
git commit -m "feat: add runtime.Run entrypoint to launch container"
```

---

## Task 5: 容器内 init 初始化逻辑（含单元测试）

**Files:**
- Create: `internal/runtime/init.go`
- Test: `internal/runtime/init_test.go`

本任务实现子进程（容器内 PID 1）的初始化。其中"从环境与 argv 解析出 hostname 和用户命令"是纯逻辑，用 TDD 单测；实际的 sethostname/mount/exec 是系统调用，在 Task 6 端到端验证。

- [ ] **Step 1: 写失败的测试**

Create `internal/runtime/init_test.go`:

```go
package runtime

import (
	"reflect"
	"testing"
)

func TestParseInitArgs(t *testing.T) {
	// Simulated argv inside the re-exec'd process:
	// os.Args = ["/proc/self/exe", "__init", "/bin/echo", "hello"]
	argv := []string{"/proc/self/exe", "__init", "/bin/echo", "hello"}

	userArgs, err := parseInitArgs(argv)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []string{"/bin/echo", "hello"}
	if !reflect.DeepEqual(userArgs, want) {
		t.Errorf("got %v, want %v", userArgs, want)
	}
}

func TestParseInitArgsMissingCommand(t *testing.T) {
	// No user command after the sentinel.
	argv := []string{"/proc/self/exe", "__init"}

	_, err := parseInitArgs(argv)
	if err == nil {
		t.Error("expected error when no command is given, got nil")
	}
}

func TestIsInitProcess(t *testing.T) {
	if !isInitProcess([]string{"/proc/self/exe", "__init", "/bin/sh"}) {
		t.Error("expected isInitProcess=true when argv[1] is __init")
	}
	if isInitProcess([]string{"basalt", "run", "alpine"}) {
		t.Error("expected isInitProcess=false for normal CLI invocation")
	}
	if isInitProcess([]string{"basalt"}) {
		t.Error("expected isInitProcess=false when only one arg")
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

VM 内执行：

```bash
go test ./internal/runtime/ -run "TestParseInitArgs|TestIsInitProcess" -v
```

Expected: 编译失败 / FAIL，提示 `parseInitArgs`、`isInitProcess` 未定义。

- [ ] **Step 3: 写最小实现**

Create `internal/runtime/init.go`:

```go
package runtime

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// isInitProcess reports whether this process was re-exec'd as the in-container
// init (i.e. argv[1] == "__init").
func isInitProcess(argv []string) bool {
	return len(argv) >= 2 && argv[1] == initSentinel
}

// parseInitArgs extracts the user command (and its args) from the re-exec'd
// argv: everything after the "__init" sentinel.
func parseInitArgs(argv []string) ([]string, error) {
	if len(argv) < 3 {
		return nil, errors.New("no command specified for container init")
	}
	return argv[2:], nil
}

// InitMain is the entrypoint executed inside the new namespaces. It sets up
// the container environment and then exec's the user command, replacing this
// process so the user command becomes PID 1 in the new PID namespace.
func InitMain() error {
	userArgs, err := parseInitArgs(os.Args)
	if err != nil {
		return err
	}

	// 1. Set hostname (UTS namespace is already isolated by the parent).
	if hn := os.Getenv("BASALT_HOSTNAME"); hn != "" {
		if err := syscall.Sethostname([]byte(hn)); err != nil {
			return err
		}
	}

	// 2. Make mount propagation private so our mounts don't leak to the host.
	//    Equivalent to: mount --make-rprivate /
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return err
	}

	// 3. Mount a fresh /proc so that `ps` etc. reflect the new PID namespace.
	//    (We are still on the host rootfs in M1; pivot_root comes in M2.)
	if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
		return err
	}

	// 4. Resolve the user command against PATH and exec it, replacing this
	//    process image. After this call, the user command IS PID 1.
	binary, err := exec.LookPath(userArgs[0])
	if err != nil {
		return err
	}
	return syscall.Exec(binary, userArgs, os.Environ())
}
```

- [ ] **Step 4: 运行测试确认通过**

VM 内执行：

```bash
go test ./internal/runtime/ -run "TestParseInitArgs|TestIsInitProcess" -v
```

Expected: PASS（三个测试函数全过）。

- [ ] **Step 5: 运行全部 runtime 单测确认无回归**

VM 内执行：

```bash
go test ./internal/runtime/ -v
```

Expected: 所有测试 PASS（Task 3 的 + 本任务的）。

- [ ] **Step 6: 提交**

```bash
git add internal/runtime/init.go internal/runtime/init_test.go
git commit -m "feat: add in-container init logic (hostname, mounts, exec)"
```

---

## Task 6: 接通 main 自举分流 + run 子命令 + 端到端验证

**Files:**
- Modify: `main.go`
- Create: `cmd/run.go`

本任务把所有部分接起来：`main` 在最早期判断是否为 `__init` 路径；`run` 子命令收集用户输入并调 `runtime.Run`。然后做真实的端到端隔离验证。

- [ ] **Step 1: 修改 main.go 加入自举分流**

`main.go` 必须在 cobra 之前判断 `__init`，因为 re-exec 后的进程不能再走正常 CLI 解析。Modify `main.go` 整体替换为：

```go
package main

import (
	"fmt"
	"os"

	"github.com/hejw/basalt/cmd"
	"github.com/hejw/basalt/internal/runtime"
)

func main() {
	// If we were re-exec'd as the in-container init, take that path BEFORE
	// cobra ever parses argv. This is the child side of the re-exec.
	if runtime.IsInitProcess(os.Args) {
		if err := runtime.InitMain(); err != nil {
			fmt.Fprintln(os.Stderr, "init error:", err)
			os.Exit(1)
		}
		return // unreachable in practice: InitMain exec's away on success.
	}

	if err := cmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
```

- [ ] **Step 2: 导出 IsInitProcess**

`isInitProcess` 当前是小写（包内私有），main 需要调用它。Modify `internal/runtime/init.go`：把 `func isInitProcess` 改名为导出的 `func IsInitProcess`，并更新 `init_test.go` 中的调用。

在 `internal/runtime/init.go` 中将：

```go
func isInitProcess(argv []string) bool {
```

改为：

```go
// IsInitProcess reports whether this process was re-exec'd as the in-container
// init (i.e. argv[1] == "__init").
func IsInitProcess(argv []string) bool {
```

在 `internal/runtime/init_test.go` 中，将 `TestIsInitProcess` 内的三处 `isInitProcess(` 改为 `IsInitProcess(`：

```go
func TestIsInitProcess(t *testing.T) {
	if !IsInitProcess([]string{"/proc/self/exe", "__init", "/bin/sh"}) {
		t.Error("expected IsInitProcess=true when argv[1] is __init")
	}
	if IsInitProcess([]string{"basalt", "run", "alpine"}) {
		t.Error("expected IsInitProcess=false for normal CLI invocation")
	}
	if IsInitProcess([]string{"basalt"}) {
		t.Error("expected IsInitProcess=false when only one arg")
	}
}
```

- [ ] **Step 3: 写 run 子命令**

Create `cmd/run.go`:

```go
package cmd

import (
	"errors"

	"github.com/hejw/basalt/internal/runtime"
	"github.com/spf13/cobra"
)

var runHostname string

var runCmd = &cobra.Command{
	Use:   "run [flags] -- COMMAND [ARG...]",
	Short: "Run a command in a new set of namespaces",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return errors.New("a command to run is required")
		}
		spec := runtime.ContainerSpec{
			Hostname: runHostname,
			Args:     args,
		}
		return runtime.Run(spec)
	},
}

func init() {
	runCmd.Flags().StringVar(&runHostname, "hostname", "basalt", "hostname inside the container")
	rootCmd.AddCommand(runCmd)
}
```

- [ ] **Step 4: 构建**

VM 内执行：

```bash
go build -o basalt . && go test ./... 
```

Expected: 编译成功；所有单测 PASS（确认导出改名没破坏测试）。

- [ ] **Step 5: 端到端验证 —— PID 隔离**

VM 内以 root 执行（namespace 操作需要权限）：

```bash
sudo ./basalt run --hostname testbox -- /bin/sh -c 'echo "PID=$$"; hostname'
```

Expected:
- `PID=1` —— 证明用户命令在新 PID namespace 内成为 PID 1。
- `testbox` —— 证明 UTS namespace 隔离 + sethostname 生效（且不影响宿主 hostname）。

- [ ] **Step 6: 端到端验证 —— /proc 隔离**

VM 内以 root 执行：

```bash
sudo ./basalt run -- /bin/sh -c 'ps -e | wc -l; ls /proc | grep -E "^[0-9]+$" | wc -l'
```

Expected: 进程数很少（个位数），证明挂载了新 /proc、PID namespace 内只能看到容器内进程，而非宿主上的全部进程。

- [ ] **Step 7: 验证宿主 hostname 未被污染**

VM 内执行（不加 sudo 运行容器后，检查 VM 自身 hostname 没变）：

```bash
hostname
```

Expected: 显示 VM 的原 hostname（如 `lima-basalt`），**不是** `testbox`，证明 UTS 隔离没有泄漏到宿主。

- [ ] **Step 8: 提交**

```bash
git add main.go cmd/run.go internal/runtime/init.go internal/runtime/init_test.go
git commit -m "feat: wire up re-exec dispatch and run command with namespace isolation"
```

---

## Self-Review 记录

**Spec coverage（针对 M1 范围）：**
- 项目骨架 + cmd 框架 → Task 2 ✓
- re-exec 自举 → Task 3（命令构造）+ Task 6（main 分流）✓
- 基础 namespace（PID/UTS/MNT）→ Task 3 Cloneflags + Task 5 InitMain + Task 6 验证 ✓
- Lima 测试环境（用户选择）→ Task 1 ✓
- M1 验证目标"能在 namespace 内跑一个进程" → Task 6 Step 5-7 ✓
- NET/IPC namespace：M1 暂不加（spec 第 3.1 节列出全部 namespace，但 NET 留给 M5 网络、IPC 可后续补；M1 聚焦 PID/UTS/MNT 三个最能验证隔离的）。这是有意的范围收窄，已在本计划 Architecture 注明。

**Placeholder scan：** 无 TBD/TODO；每个代码步骤都给出完整代码；每个命令都给出 Expected。

**Type consistency：** `ContainerSpec{Hostname, Args}` 在 Task 3 定义，Task 4/6 一致使用；`initSentinel` 常量在 Task 3 定义，Task 5 复用；`IsInitProcess` 在 Task 5 定义为 `isInitProcess` 后于 Task 6 Step 2 显式改名为导出版本并同步更新测试，无遗留小写调用。

**已知后续衔接：** M1 仍在宿主 rootfs 上运行（未 pivot_root），因此容器内看到的是 VM 的文件系统。M2 引入 overlayfs + pivot_root 后，容器才有独立 rootfs。本计划 Architecture 已说明此边界。
