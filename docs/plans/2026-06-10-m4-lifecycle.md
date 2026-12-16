# basalt M4: 状态持久化 + 容器生命周期 Implementation Plan

**Goal:** 把容器从"run 完即清理的临时进程"变成"可管理的持久对象":容器元数据落盘,支持后台运行(-d),提供 ps/inspect/logs/stop/rm/exec 完整生命周期命令,并用状态对账(reconcile)在无 daemon 架构下保持状态准确。

**Architecture:** 新增 `internal/state` 包,负责容器元数据(config.json)落盘、读取、列举、状态对账。`runtime.Run` 不再在容器退出后清理 rootfs/cgroup——清理移到 `rm` 时。新增后台运行:`-d` 时父进程启动容器后,让容器进程脱离(setsid + 父进程返回),元数据记录 PID;前台运行(默认)仍阻塞等待。`ps` 遍历 state 目录读 config 并校验 PID 存活做对账。`exec` 用 setns 进入已有容器的全部 namespace。stop 发信号。logs 读重定向的日志文件。

**Tech Stack:** Go 1.22 标准库(encoding/json、os、syscall、os/signal),Linux setns(经 nsenter 语义)、setsid。无新外部依赖。

**运行约定(与前序里程碑相同):** 代码在宿主 macOS `/Users/hejw/basalt` 编辑。所有 `go build`/`go test`/运行 `basalt` 在 **Lima VM `basalt` 内**执行:`limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && <命令>'`。涉及 namespace/cgroup/写 /var/lib 需 root(sudo)。VM 内 Go 1.22.2 linux/arm64。GOPROXY 已配 goproxy.cn,不要用 apt。git 在宿主跑;commit author 用 `git -c user.name="basalt" -c user.email="dev@basalt.local"`。alpine:latest 镜像已在 /var/lib/basalt(M2 导入)。

**前置:** 开始前创建并切换到特性分支 `m4-lifecycle`(从 master 切出)。

---

## 关键架构转变(务必理解)

**M1-M3:** `Run` 在容器退出后 `defer cleanup()`(卸载 overlay、删 cgroup、删容器目录)。容器是临时的。

**M4 起:** 容器是持久对象。
- `run` 创建容器目录、写 config.json(status=running, pid)、启动容器。容器退出后**不自动清理**——只更新 config(status=exited, exit_code)。rootfs/cgroup/目录保留。
- `rm` 才做清理(卸载 overlay、删 cgroup、删容器目录、删 config)。
- 因此 `prepareRootfs` 返回的 cleanup 不再由 Run 的 defer 调用,而是保存信息供 rm 用。M4 改为:rm 时根据 config 里记录的信息重新卸载/删除。

**前台 vs 后台:**
- 前台(默认):run 阻塞等待容器退出,退出后更新 config status=exited+exit_code,**不删容器**(可被 ps 看到、被 rm 删)。
- 后台(`-d`):run 启动容器、写 config、打印容器 id 后**立即返回**,容器进程在后台继续。需要容器进程脱离父进程(否则父进程是 basalt CLI,它返回后容器会被 reparent 但仍在跑)。

---

## File Structure

| 文件 | 职责 |
|------|------|
| `internal/state/container.go` | Container 结构体(config.json 模型)+ Status 常量 |
| `internal/state/store.go` | StateStore:Save/Load/List/Remove container config;路径管理 |
| `internal/state/store_test.go` | Save/Load/List 往返 + Remove 单测(用临时目录) |
| `internal/state/reconcile.go` | reconcile:校验 pid 是否存活(/proc/<pid>),running 但进程没了则标记 exited |
| `internal/state/reconcile_test.go` | pidAlive + reconcile 逻辑单测 |
| `internal/runtime/parent.go`(改) | Run 接受 id+生成 config 落盘;前台等待后更新 status;-d 后台脱离;不再 defer cleanup |
| `internal/runtime/detach.go` | 后台运行:setsid 让容器进程脱离会话;Detach 字段 |
| `internal/runtime/logs.go` | 容器 stdout/stderr 重定向到日志文件 |
| `internal/runtime/exec.go` | ExecInContainer:setns 进入目标容器 namespace 执行命令 |
| `internal/runtime/stop.go` | StopContainer:向容器 PID 发 SIGTERM |
| `internal/runtime/remove.go` | RemoveContainer:卸载 overlay、删 cgroup、删目录、删 config |
| `cmd/run.go`(改) | 加 `-d`/`--detach`、`--name` flag;run 接通 state |
| `cmd/ps.go` | `ps` 命令:列容器(reconcile 后) |
| `cmd/inspect.go` | `inspect <id>`:打印容器 config JSON |
| `cmd/logs.go` | `logs <id>`:打印容器日志 |
| `cmd/stop.go` | `stop <id>`:停止容器 |
| `cmd/rm.go` | `rm <id>`:删除容器 |
| `cmd/exec.go` | `exec <id> -- <cmd>`:在容器内执行命令 |

依赖方向:`cmd` → `internal/runtime` → `internal/state`(+ image + cgroups)。state 包独立。

---

## Task 1: Container 模型 + StateStore(Save/Load/List/Remove)

**Files:**
- Create: `internal/state/container.go`
- Create: `internal/state/store.go`
- Test: `internal/state/store_test.go`

- [ ] **Step 1: 写失败的测试**

创建 `/Users/hejw/basalt/internal/state/store_test.go`:

```go
package state

import (
	"path/filepath"
	"testing"
)

func TestSaveLoad(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "lib"))
	c := &Container{
		ID:       "abc123",
		Name:     "web",
		Image:    "alpine:latest",
		Cmd:      []string{"/bin/sh"},
		Status:   StatusRunning,
		PID:      4242,
		CgroupID: "abc123",
	}
	if err := s.Save(c); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := s.Load("abc123")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Name != "web" || got.Image != "alpine:latest" || got.Status != StatusRunning || got.PID != 4242 {
		t.Errorf("loaded container mismatch: %+v", got)
	}
	if len(got.Cmd) != 1 || got.Cmd[0] != "/bin/sh" {
		t.Errorf("cmd mismatch: %v", got.Cmd)
	}
}

func TestLoadMissing(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.Load("nope"); err == nil {
		t.Error("expected error loading missing container")
	}
}

func TestList(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "lib"))
	for _, id := range []string{"aaa", "bbb", "ccc"} {
		if err := s.Save(&Container{ID: id, Status: StatusRunning}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 3 {
		t.Errorf("expected 3 containers, got %d", len(list))
	}
}

func TestRemove(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "lib"))
	if err := s.Save(&Container{ID: "x", Status: StatusExited}); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove("x"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := s.Load("x"); err == nil {
		t.Error("expected container gone after Remove")
	}
}

func TestListEmpty(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "lib"))
	list, err := s.List()
	if err != nil {
		t.Fatalf("List on empty: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("expected 0, got %d", len(list))
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/state/ -v'
```
Expected: 编译失败,Container/Store/NewStore 等未定义。

- [ ] **Step 3: 写 Container 模型**

创建 `/Users/hejw/basalt/internal/state/container.go`:

```go
// Package state persists container metadata to disk so containers survive as
// manageable objects across CLI invocations (there is no daemon).
package state

import "time"

// Status values for a container's lifecycle.
const (
	StatusCreated = "created"
	StatusRunning = "running"
	StatusExited  = "exited"
	StatusStopped = "stopped"
)

// PortMapping is a host:container port pair (populated by the network milestone).
type PortMapping struct {
	Host      int `json:"host"`
	Container int `json:"container"`
}

// Mount is a bind mount source:target (populated by the volume milestone).
type Mount struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

// Container is the on-disk metadata model, serialized to config.json.
type Container struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Image     string        `json:"image"`
	Cmd       []string      `json:"cmd"`
	Status    string        `json:"status"`
	PID       int           `json:"pid"`
	IP        string        `json:"ip,omitempty"`
	Ports     []PortMapping `json:"ports,omitempty"`
	Mounts    []Mount       `json:"mounts,omitempty"`
	CgroupID  string        `json:"cgroup_id,omitempty"`
	Rootfs    string        `json:"rootfs,omitempty"`
	CreatedAt time.Time     `json:"created_at"`
	ExitCode  *int          `json:"exit_code"`
}
```

- [ ] **Step 4: 写 StateStore**

创建 `/Users/hejw/basalt/internal/state/store.go`:

```go
package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// DefaultRoot is the default on-disk location, matching the image store root.
const DefaultRoot = "/var/lib/basalt"

// Store reads and writes container metadata under <root>/containers/<id>/.
type Store struct {
	Root string
}

// NewStore returns a Store rooted at the given directory.
func NewStore(root string) *Store {
	return &Store{Root: root}
}

// DefaultStore returns a Store rooted at DefaultRoot.
func DefaultStore() *Store {
	return &Store{Root: DefaultRoot}
}

// containerDir returns <root>/containers/<id>.
func (s *Store) containerDir(id string) string {
	return filepath.Join(s.Root, "containers", id)
}

// configPath returns the config.json path for a container.
func (s *Store) configPath(id string) string {
	return filepath.Join(s.containerDir(id), "config.json")
}

// Save writes the container's config.json, creating its directory if needed.
func (s *Store) Save(c *Container) error {
	if err := os.MkdirAll(s.containerDir(c.ID), 0755); err != nil {
		return fmt.Errorf("create container dir: %w", err)
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal container: %w", err)
	}
	if err := os.WriteFile(s.configPath(c.ID), data, 0644); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

// Load reads a container's config.json by id.
func (s *Store) Load(id string) (*Container, error) {
	data, err := os.ReadFile(s.configPath(id))
	if err != nil {
		return nil, fmt.Errorf("load container %q: %w", id, err)
	}
	var c Container
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse container %q: %w", id, err)
	}
	return &c, nil
}

// List returns all stored containers. A missing containers/ dir means none.
func (s *Store) List() ([]*Container, error) {
	dir := filepath.Join(s.Root, "containers")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list containers: %w", err)
	}
	var out []*Container
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		c, err := s.Load(e.Name())
		if err != nil {
			// Skip dirs without a valid config (e.g. partially removed).
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

// Remove deletes a container's entire directory (config + upper/work/merged).
func (s *Store) Remove(id string) error {
	if err := os.RemoveAll(s.containerDir(id)); err != nil {
		return fmt.Errorf("remove container %q: %w", id, err)
	}
	return nil
}
```

- [ ] **Step 5: 运行测试确认通过**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/state/ -v'
```
Expected: PASS(TestSaveLoad、TestLoadMissing、TestList、TestRemove、TestListEmpty 全过)。

- [ ] **Step 6: 提交**

```
cd /Users/hejw/basalt && git add internal/state/container.go internal/state/store.go internal/state/store_test.go && git -c user.name="basalt" -c user.email="dev@basalt.local" commit -m "feat(state): add container model and metadata store"
```

---

## Task 2: 状态对账(reconcile)

**Files:**
- Create: `internal/state/reconcile.go`
- Test: `internal/state/reconcile_test.go`

无 daemon,容器进程退出时没人更新 config。reconcile 在读取时校验:status=running 但 PID 不存活 → 标记 exited。

- [ ] **Step 1: 写失败的测试**

创建 `/Users/hejw/basalt/internal/state/reconcile_test.go`:

```go
package state

import (
	"os"
	"testing"
)

func TestPidAlive(t *testing.T) {
	// Our own pid is alive.
	if !pidAlive(os.Getpid()) {
		t.Error("expected own pid to be alive")
	}
	// PID 0 / clearly-dead pid. Use a very high pid unlikely to exist.
	if pidAlive(2147483646) {
		t.Error("expected huge pid to be dead")
	}
}

func TestReconcileMarksDeadRunningAsExited(t *testing.T) {
	c := &Container{ID: "x", Status: StatusRunning, PID: 2147483646}
	changed := reconcile(c)
	if !changed {
		t.Error("expected reconcile to report a change")
	}
	if c.Status != StatusExited {
		t.Errorf("expected status exited, got %q", c.Status)
	}
}

func TestReconcileLeavesAliveRunning(t *testing.T) {
	c := &Container{ID: "y", Status: StatusRunning, PID: os.Getpid()}
	changed := reconcile(c)
	if changed {
		t.Error("expected no change for an alive running container")
	}
	if c.Status != StatusRunning {
		t.Errorf("expected status still running, got %q", c.Status)
	}
}

func TestReconcileIgnoresExited(t *testing.T) {
	c := &Container{ID: "z", Status: StatusExited, PID: 2147483646}
	changed := reconcile(c)
	if changed {
		t.Error("expected no change for already-exited container")
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/state/ -run "TestPidAlive|TestReconcile" -v'
```
Expected: 编译失败,pidAlive/reconcile 未定义。

- [ ] **Step 3: 写实现**

创建 `/Users/hejw/basalt/internal/state/reconcile.go`:

```go
package state

import (
	"os"
	"syscall"
)

// pidAlive reports whether a process with the given pid currently exists.
// It uses signal 0, which performs error checking without sending a signal.
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// On Unix, FindProcess always succeeds; Signal(0) probes liveness.
	err = proc.Signal(syscall.Signal(0))
	return err == nil
}

// reconcile updates a container whose recorded status no longer matches reality.
// A container marked running whose process has died is re-marked exited. It
// returns true if it changed the container (caller should persist it).
func reconcile(c *Container) bool {
	if c.Status == StatusRunning && !pidAlive(c.PID) {
		c.Status = StatusExited
		return true
	}
	return false
}

// Reconcile applies reconcile to a container and persists it if changed.
func (s *Store) Reconcile(c *Container) error {
	if reconcile(c) {
		return s.Save(c)
	}
	return nil
}
```

- [ ] **Step 4: 运行测试确认通过**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/state/ -v'
```
Expected: PASS(reconcile 测试 + Task 1 的 store 测试)。

注意:`pidAlive` 用 Signal(0) 探测。非 root 时对别的用户进程可能返回 EPERM(进程存在但无权限),此处用我们自己的 pid 测试(EPERM 不会发生)。reconcile 语义:EPERM 意味着进程存在,所以 `err == nil` 才算活——更严谨可把 EPERM 也视为活,但 M4 容器进程都是 root 起的,简化处理。若审查认为需处理 EPERM,可改。

- [ ] **Step 5: 提交**

```
cd /Users/hejw/basalt && git add internal/state/reconcile.go internal/state/reconcile_test.go && git -c user.name="basalt" -c user.email="dev@basalt.local" commit -m "feat(state): add status reconciliation for dead container processes"
```

---

## Task 3: 容器日志重定向

**Files:**
- Create: `internal/runtime/logs.go`
- Test: `internal/runtime/logs_test.go`

容器 stdout/stderr 在后台运行时需重定向到日志文件,供 `logs` 命令读取。前台运行直接连终端。本任务提供打开日志文件和读取日志的辅助函数。

- [ ] **Step 1: 写失败的测试**

创建 `/Users/hejw/basalt/internal/runtime/logs_test.go`:

```go
package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLogPath(t *testing.T) {
	got := logPath("/var/lib/basalt", "abc")
	want := "/var/lib/basalt/containers/abc/output.log"
	if got != want {
		t.Errorf("logPath = %q, want %q", got, want)
	}
}

func TestReadLogs(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "containers", "abc")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "output.log"), []byte("hello\nworld\n"), 0644); err != nil {
		t.Fatal(err)
	}
	data, err := ReadLogs(root, "abc")
	if err != nil {
		t.Fatalf("ReadLogs: %v", err)
	}
	if string(data) != "hello\nworld\n" {
		t.Errorf("logs = %q", data)
	}
}

func TestReadLogsMissing(t *testing.T) {
	// No log file yet → return empty, no error (container may not have logged).
	data, err := ReadLogs(t.TempDir(), "abc")
	if err != nil {
		t.Fatalf("expected no error for missing log, got %v", err)
	}
	if len(data) != 0 {
		t.Errorf("expected empty, got %q", data)
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/runtime/ -run "TestLogPath|TestReadLogs" -v'
```
Expected: 编译失败,logPath/ReadLogs 未定义。

- [ ] **Step 3: 写实现**

创建 `/Users/hejw/basalt/internal/runtime/logs.go`:

```go
package runtime

import (
	"fmt"
	"os"
	"path/filepath"
)

// logPath returns the combined stdout/stderr log file path for a container.
func logPath(root, id string) string {
	return filepath.Join(root, "containers", id, "output.log")
}

// openLogFile creates/truncates and opens a container's log file for writing.
func openLogFile(root, id string) (*os.File, error) {
	p := logPath(root, id)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	return f, nil
}

// ReadLogs returns a container's logged output. A missing log file yields empty
// output and no error (the container may not have written anything yet).
func ReadLogs(root, id string) ([]byte, error) {
	data, err := os.ReadFile(logPath(root, id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read logs for %q: %w", id, err)
	}
	return data, nil
}
```

- [ ] **Step 4: 运行测试确认通过**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/runtime/ -run "TestLogPath|TestReadLogs" -v'
```
Expected: PASS(TestLogPath、TestReadLogs、TestReadLogsMissing)。

- [ ] **Step 5: 提交**

```
cd /Users/hejw/basalt && git add internal/runtime/logs.go internal/runtime/logs_test.go && git -c user.name="basalt" -c user.email="dev@basalt.local" commit -m "feat(runtime): add container log file helpers"
```

---

## Task 4: Run 集成 state + 前台/后台运行

**Files:**
- Modify: `internal/runtime/parent.go`
- Modify: `internal/runtime/parent_test.go`

核心改动:Run 不再 defer cleanup;改为写 config.json 并按前台/后台分流。ContainerSpec 加 Name/Detach 字段。Run 返回容器 id。

- [ ] **Step 1: 改 ContainerSpec 加 Name/Detach 字段**

用 Edit 改 `/Users/hejw/basalt/internal/runtime/parent.go`。将 ContainerSpec:
```go
// ContainerSpec describes what to run inside the new namespaces.
type ContainerSpec struct {
	Hostname string
	Image    string   // image ref "name:tag"; empty means use the host rootfs (M1 behavior)
	Memory   string   // memory limit like "256m"; empty means no limit
	CPU      string   // cpu limit like "0.5" or "50%"; empty means no limit
	Args     []string // user command + args, e.g. ["/bin/sh", "-c", "echo hi"]
}
```
替换为:
```go
// ContainerSpec describes what to run inside the new namespaces.
type ContainerSpec struct {
	Hostname string
	Name     string   // human-friendly container name; empty means use the id
	Image    string   // image ref "name:tag"; empty means use the host rootfs (M1 behavior)
	Memory   string   // memory limit like "256m"; empty means no limit
	CPU      string   // cpu limit like "0.5" or "50%"; empty means no limit
	Detach   bool     // run in background and return immediately
	Args     []string // user command + args, e.g. ["/bin/sh", "-c", "echo hi"]
}
```

- [ ] **Step 2: 替换 Run 函数**

用 Edit 把整个 Run 函数替换为下面的版本。关键变化:写 config.json;前台等待后更新 status+exit_code;后台用 Setsid 脱离并立即返回;**不再 defer cleanup**(清理交给 rm)。

将现有 Run 函数(从 `// Run launches the container` 到结尾 `}`)整体替换为:
```go
// Run creates a container: prepares rootfs (if an image is set) and a cgroup
// (if limits are set), records metadata to disk, launches it, and either waits
// (foreground) or detaches (background). It returns the container id. Cleanup
// of rootfs/cgroup is deferred to `rm`, not done here — the container persists.
func Run(spec ContainerSpec) (string, error) {
	st := state.DefaultStore()

	id, err := newContainerID()
	if err != nil {
		return "", err
	}
	name := spec.Name
	if name == "" {
		name = id
	}

	var rootfs string
	if spec.Image != "" {
		merged, _, err := prepareRootfs(image.DefaultStore(), spec.Image, id)
		if err != nil {
			return "", err
		}
		// NOTE: do not call the cleanup func here; `rm` unmounts/removes later.
		rootfs = merged
	}

	var cg *cgroups.Cgroup
	var syncRead, syncWrite *os.File
	hasLimits := spec.Memory != "" || spec.CPU != ""
	if hasLimits {
		cg, err = cgroups.New(id)
		if err != nil {
			return "", err
		}
		if spec.Memory != "" {
			if err := cg.SetMemory(spec.Memory); err != nil {
				return "", err
			}
		}
		if spec.CPU != "" {
			if err := cg.SetCPU(spec.CPU); err != nil {
				return "", err
			}
		}
		syncRead, syncWrite, err = os.Pipe()
		if err != nil {
			return "", fmt.Errorf("create sync pipe: %w", err)
		}
		defer syncRead.Close()
		defer syncWrite.Close()
	}

	cmd := buildInitCommand(spec, rootfs, syncRead)

	// For background containers, detach into a new session so the container
	// survives this CLI process exiting; redirect output to the log file.
	var logFile *os.File
	if spec.Detach {
		logFile, err = openLogFile(st.Root, id)
		if err != nil {
			return "", err
		}
		cmd.Stdin = nil
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.Setsid = true
	}

	if err := cmd.Start(); err != nil {
		if logFile != nil {
			logFile.Close()
		}
		return "", err
	}

	cgroupID := ""
	if cg != nil {
		cgroupID = id
		if err := cg.AddProcess(cmd.Process.Pid); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return "", err
		}
		if _, err := syncWrite.Write([]byte{1}); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return "", fmt.Errorf("signal child to proceed: %w", err)
		}
	}

	c := &state.Container{
		ID:        id,
		Name:      name,
		Image:     spec.Image,
		Cmd:       spec.Args,
		Status:    state.StatusRunning,
		PID:       cmd.Process.Pid,
		CgroupID:  cgroupID,
		Rootfs:    rootfs,
		CreatedAt: time.Now().UTC(),
	}
	if err := st.Save(c); err != nil {
		return "", err
	}

	if spec.Detach {
		// Background: close our copy of the log file and return immediately.
		// The container keeps running in its own session.
		if logFile != nil {
			logFile.Close()
		}
		return id, nil
	}

	// Foreground: wait for the container to exit, then record the result.
	waitErr := cmd.Wait()
	code := 0
	if waitErr != nil {
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else {
			code = 1
		}
	}
	c.Status = state.StatusExited
	c.ExitCode = &code
	if err := st.Save(c); err != nil {
		return id, err
	}
	return id, nil
}
```

- [ ] **Step 3: 更新 import 块**

用 Edit 改 parent.go 的 import 块。将:
```go
import (
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"github.com/hejw/basalt/internal/cgroups"
	"github.com/hejw/basalt/internal/image"
)
```
替换为:
```go
import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/cgroups"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/state"
)
```

- [ ] **Step 4: 构建确认编译通过**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build ./...'
```
Expected: 编译失败!因为 cmd/run.go 调用的是旧的 `Run(spec) error`(单返回值),现在 Run 返回 `(string, error)`。这是预期的——下一步 Task 5 改 cmd/run.go。**但本任务要保证 internal/runtime 包自身能编译**。先单独测 runtime 包的编译(不含 cmd):
```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build ./internal/...'
```
Expected: internal 包编译通过。cmd 包会因签名不匹配报错,那是 Task 5 修。

- [ ] **Step 5: parent_test.go 无需改动(确认)**

parent_test.go 测的是 buildInitCommand(签名没变),不测 Run。确认它仍通过:
```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/runtime/ -run TestBuildInitCommand -v'
```
Expected: buildInitCommand 相关测试 PASS。

- [ ] **Step 6: 提交**

注意:此时 cmd 包编译不过(Run 签名变了),但这是计划内的——Task 5 会修。只提交 internal 改动:
```
cd /Users/hejw/basalt && git add internal/runtime/parent.go && git -c user.name="basalt" -c user.email="dev@basalt.local" commit -m "feat(runtime): persist container state, support detach; defer cleanup to rm"
```

---

## Task 5: cmd/run.go 接通(-d/--name)+ ps 命令

**Files:**
- Modify: `cmd/run.go`
- Create: `cmd/ps.go`

- [ ] **Step 1: 改 cmd/run.go 适配新 Run 签名 + 加 -d/--name**

用 Edit 改 `/Users/hejw/basalt/cmd/run.go`。

(1a) 变量块加 detach/name。将:
```go
var (
	runHostname string
	runImage    string
	runMemory   string
	runCPU      string
)
```
替换为:
```go
var (
	runHostname string
	runImage    string
	runMemory   string
	runCPU      string
	runName     string
	runDetach   bool
)
```

(1b) RunE 适配新签名(Run 现在返回 (string, error))。将整个 RunE 函数体里的 spec 构造与调用:
```go
		spec := runtime.ContainerSpec{
			Hostname: runHostname,
			Image:    runImage,
			Memory:   runMemory,
			CPU:      runCPU,
			Args:     args,
		}
		return runtime.Run(spec)
```
替换为:
```go
		spec := runtime.ContainerSpec{
			Hostname: runHostname,
			Name:     runName,
			Image:    runImage,
			Memory:   runMemory,
			CPU:      runCPU,
			Detach:   runDetach,
			Args:     args,
		}
		id, err := runtime.Run(spec)
		if err != nil {
			return err
		}
		if runDetach {
			// Print the container id like docker does for detached runs.
			fmt.Println(id)
		}
		return nil
```

(1c) 确保 cmd/run.go 导入了 fmt。查看文件顶部 import,如果没有 `"fmt"` 就加上。当前 run.go 的 import 是:
```go
import (
	"errors"

	"github.com/hejw/basalt/internal/runtime"
	"github.com/spf13/cobra"
)
```
注意:之前 Task(M3)可能已移除 errors(若 run.go 还有 errors 用法则保留)。把 import 改为:
```go
import (
	"fmt"

	"github.com/hejw/basalt/internal/runtime"
	"github.com/spf13/cobra"
)
```
注意:如果当前 run.go 里还在用 `errors`(比如 cobra.MinimumNArgs 之外的地方),不要删 errors。先 Read 当前 run.go 确认。原始 run.go RunE 用过 `errors.New`,但 M2 的质量审查已移除死分支,所以 errors 可能已不再使用。Read 后按实际处理:只保留实际用到的 import。

(1d) init() 加两个 flag。将:
```go
	runCmd.Flags().StringVar(&runCPU, "cpu", "", "cpu limit, e.g. 0.5 or 50%; empty means no limit")
	rootCmd.AddCommand(runCmd)
```
替换为:
```go
	runCmd.Flags().StringVar(&runCPU, "cpu", "", "cpu limit, e.g. 0.5 or 50%; empty means no limit")
	runCmd.Flags().StringVar(&runName, "name", "", "assign a name to the container")
	runCmd.Flags().BoolVarP(&runDetach, "detach", "d", false, "run container in background and print its id")
	rootCmd.AddCommand(runCmd)
```

- [ ] **Step 2: 写 ps 命令**

创建 `/Users/hejw/basalt/cmd/ps.go`:

```go
package cmd

import (
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/hejw/basalt/internal/state"
	"github.com/spf13/cobra"
)

var psAll bool

var psCmd = &cobra.Command{
	Use:   "ps",
	Short: "List containers",
	RunE: func(cmd *cobra.Command, args []string) error {
		st := state.DefaultStore()
		list, err := st.List()
		if err != nil {
			return err
		}

		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "CONTAINER ID\tNAME\tIMAGE\tSTATUS\tPID")
		for _, c := range list {
			// Reconcile: a container marked running whose process died is
			// re-marked exited (and persisted).
			if err := st.Reconcile(c); err != nil {
				return err
			}
			if !psAll && c.Status != state.StatusRunning {
				continue
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\n", c.ID, c.Name, c.Image, c.Status, c.PID)
		}
		return w.Flush()
	},
}

func init() {
	psCmd.Flags().BoolVarP(&psAll, "all", "a", false, "show all containers (default shows just running)")
	rootCmd.AddCommand(psCmd)
}
```

- [ ] **Step 3: 构建 + 全部测试**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build -o basalt . && go vet ./... && go test ./...'
```
Expected: 编译通过(Run 签名匹配了);所有测试 PASS。

- [ ] **Step 4: 端到端 — 前台 run 后 ps 能看到 exited 容器**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && sudo ./basalt run --image alpine:latest --name fgtest -- /bin/sh -c "echo hi" && echo "--- ps -a ---" && sudo ./basalt ps -a'
```
Expected: 容器跑完打印 hi;`ps -a` 显示一行 fgtest 容器,STATUS=exited。

- [ ] **Step 5: 端到端 — 后台 run(-d)打印 id,ps 显示 running**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && id=$(sudo ./basalt run -d --image alpine:latest --name bgtest -- /bin/sh -c "sleep 5") && echo "started: $id" && echo "--- ps ---" && sudo ./basalt ps'
```
Expected: 打印容器 id(12 hex);`ps`(不带 -a)显示 bgtest 容器 STATUS=running、PID 非零。

- [ ] **Step 6: 端到端 — reconcile:等后台容器退出后 ps 显示 exited**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && sudo ./basalt run -d --image alpine:latest --name recon -- /bin/sh -c "sleep 2" >/dev/null; echo "waiting for it to exit..."; sleep 3; echo "--- ps -a (should show exited after reconcile) ---"; sudo ./basalt ps -a | grep recon'
```
Expected: sleep 2 的容器退出后,`ps -a` 经 reconcile 把它标记为 exited(STATUS=exited)。这验证了无 daemon 的状态对账。

- [ ] **Step 7: 提交**

```
cd /Users/hejw/basalt && git add cmd/run.go cmd/ps.go && git -c user.name="basalt" -c user.email="dev@basalt.local" commit -m "feat(cmd): wire run to state with -d/--name; add ps with reconcile"
```

---

## Task 6: inspect + logs 命令

**Files:**
- Create: `cmd/inspect.go`
- Create: `cmd/logs.go`

- [ ] **Step 1: 写 inspect 命令**

创建 `/Users/hejw/basalt/cmd/inspect.go`:

```go
package cmd

import (
	"encoding/json"
	"fmt"

	"github.com/hejw/basalt/internal/state"
	"github.com/spf13/cobra"
)

var inspectCmd = &cobra.Command{
	Use:   "inspect <id>",
	Short: "Show a container's metadata as JSON",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		st := state.DefaultStore()
		c, err := st.Load(args[0])
		if err != nil {
			return err
		}
		if err := st.Reconcile(c); err != nil {
			return err
		}
		data, err := json.MarshalIndent(c, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(data))
		return nil
	},
}

func init() {
	rootCmd.AddCommand(inspectCmd)
}
```

- [ ] **Step 2: 写 logs 命令**

创建 `/Users/hejw/basalt/cmd/logs.go`:

```go
package cmd

import (
	"os"

	"github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/state"
	"github.com/spf13/cobra"
)

var logsCmd = &cobra.Command{
	Use:   "logs <id>",
	Short: "Show a container's output (background containers only)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		// Validate the container exists before reading logs.
		st := state.DefaultStore()
		if _, err := st.Load(args[0]); err != nil {
			return err
		}
		data, err := runtime.ReadLogs(st.Root, args[0])
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(data)
		return err
	},
}

func init() {
	rootCmd.AddCommand(logsCmd)
}
```

- [ ] **Step 3: 构建 + 测试**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build -o basalt . && go test ./...'
```
Expected: 编译通过;测试 PASS。

- [ ] **Step 4: 端到端 — inspect 打印容器 JSON**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && id=$(sudo ./basalt run -d --image alpine:latest --name insp -- /bin/sh -c "sleep 3") && echo "--- inspect ---" && sudo ./basalt inspect "$id"'
```
Expected: 打印该容器的 config JSON,含 id/name=insp/image=alpine:latest/status=running/pid 等字段。

- [ ] **Step 5: 端到端 — logs 显示后台容器输出**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && id=$(sudo ./basalt run -d --image alpine:latest --name logtest -- /bin/sh -c "echo line1; echo line2") && sleep 1 && echo "--- logs ---" && sudo ./basalt logs "$id"'
```
Expected: 打印 `line1` 和 `line2`(后台容器的 stdout 被重定向到 output.log,logs 读取它)。

- [ ] **Step 6: 提交**

```
cd /Users/hejw/basalt && git add cmd/inspect.go cmd/logs.go && git -c user.name="basalt" -c user.email="dev@basalt.local" commit -m "feat(cmd): add inspect and logs commands"
```

---

## Task 7: stop 命令(发信号停止容器)

**Files:**
- Create: `internal/runtime/stop.go`
- Create: `cmd/stop.go`

- [ ] **Step 1: 写 StopContainer 实现**

创建 `/Users/hejw/basalt/internal/runtime/stop.go`:

```go
package runtime

import (
	"fmt"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/state"
)

// StopContainer sends SIGTERM to the container's process and updates its state
// to stopped. If the process is already gone, it just reconciles the state.
func StopContainer(st *state.Store, id string) error {
	c, err := st.Load(id)
	if err != nil {
		return err
	}
	if c.Status != state.StatusRunning {
		return st.Reconcile(c)
	}

	if err := syscall.Kill(c.PID, syscall.SIGTERM); err != nil {
		if err == syscall.ESRCH {
			c.Status = state.StatusExited
			return st.Save(c)
		}
		return fmt.Errorf("send SIGTERM to pid %d: %w", c.PID, err)
	}

	// Give it up to ~1s to exit, then escalate to SIGKILL if still alive.
	for i := 0; i < 10; i++ {
		if err := syscall.Kill(c.PID, syscall.Signal(0)); err == syscall.ESRCH {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := syscall.Kill(c.PID, syscall.Signal(0)); err == nil {
		_ = syscall.Kill(c.PID, syscall.SIGKILL)
	}

	c.Status = state.StatusStopped
	return st.Save(c)
}
```

- [ ] **Step 2: 写 stop 命令**

创建 `/Users/hejw/basalt/cmd/stop.go`:

```go
package cmd

import (
	"fmt"

	"github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/state"
	"github.com/spf13/cobra"
)

var stopCmd = &cobra.Command{
	Use:   "stop <id>",
	Short: "Stop a running container (SIGTERM, then SIGKILL)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		st := state.DefaultStore()
		if err := runtime.StopContainer(st, args[0]); err != nil {
			return err
		}
		fmt.Println(args[0])
		return nil
	},
}

func init() {
	rootCmd.AddCommand(stopCmd)
}
```

- [ ] **Step 3: 构建 + 测试**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build -o basalt . && go test ./...'
```
Expected: 编译通过;测试 PASS。

- [ ] **Step 4: 端到端 — stop 一个后台容器**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && id=$(sudo ./basalt run -d --image alpine:latest --name stoptest -- /bin/sh -c "sleep 30") && echo "running: $id" && sudo ./basalt ps | grep stoptest && echo "--- stop ---" && sudo ./basalt stop "$id" && sleep 1 && echo "--- ps -a after stop ---" && sudo ./basalt ps -a | grep stoptest; sudo ./basalt rm -f "$id" >/dev/null 2>&1 || true'
```
Expected: 容器先 running;stop 后 `ps -a` 显示 STATUS=stopped,不再 running。证明 SIGTERM 终止了 sleep 30。

- [ ] **Step 5: 提交**

```
cd /Users/hejw/basalt && git add internal/runtime/stop.go cmd/stop.go && git -c user.name="basalt" -c user.email="dev@basalt.local" commit -m "feat: add stop command (SIGTERM with SIGKILL escalation)"
```

---

## Task 8: rm 命令(清理容器)

**Files:**
- Create: `internal/runtime/remove.go`
- Modify: `internal/cgroups/cgroups.go`
- Create: `cmd/rm.go`

rm 承接了原本 M1-M3 在 Run 退出时做的清理(卸载 overlay、删 cgroup、删目录)。

- [ ] **Step 1: 给 cgroups 包加 FromID 构造函数**

用 Edit 改 `/Users/hejw/basalt/internal/cgroups/cgroups.go`,在 `New` 函数之后添加:
```go

// FromID returns a Cgroup handle for an existing container id without creating
// any directory. Use it for teardown (Delete) of a previously created cgroup.
func FromID(id string) *Cgroup {
	return &Cgroup{root: defaultRoot, id: id}
}
```
验证编译:
```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build ./internal/cgroups/'
```
Expected: 编译通过。

- [ ] **Step 2: 写 RemoveContainer 实现**

创建 `/Users/hejw/basalt/internal/runtime/remove.go`:

```go
package runtime

import (
	"fmt"
	"path/filepath"
	"syscall"

	"github.com/hejw/basalt/internal/cgroups"
	"github.com/hejw/basalt/internal/state"
)

// RemoveContainer tears down a container: refuses if still running (unless
// force), unmounts its overlay rootfs, deletes its cgroup, and removes its
// on-disk directory and metadata. This is where the cleanup that earlier
// milestones did at Run-exit now happens.
func RemoveContainer(st *state.Store, id string, force bool) error {
	c, err := st.Load(id)
	if err != nil {
		return err
	}

	if err := st.Reconcile(c); err != nil {
		return err
	}
	if c.Status == state.StatusRunning && !force {
		return fmt.Errorf("container %q is running; stop it first or use --force", id)
	}
	if c.Status == state.StatusRunning && force {
		_ = syscall.Kill(c.PID, syscall.SIGKILL)
	}

	// Unmount the overlay merged dir if a rootfs was prepared.
	if c.Rootfs != "" {
		_ = syscall.Unmount(c.Rootfs, syscall.MNT_DETACH)
	} else {
		merged := filepath.Join(st.Root, "containers", id, "merged")
		_ = syscall.Unmount(merged, syscall.MNT_DETACH)
	}

	// Delete the cgroup if one was created.
	if c.CgroupID != "" {
		cg := cgroups.FromID(c.CgroupID)
		_ = cg.Delete()
	}

	// Remove the container directory (config.json, upper/work/merged, logs).
	if err := st.Remove(id); err != nil {
		return err
	}
	return nil
}
```

- [ ] **Step 3: 写 rm 命令**

创建 `/Users/hejw/basalt/cmd/rm.go`:

```go
package cmd

import (
	"fmt"

	"github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/state"
	"github.com/spf13/cobra"
)

var rmForce bool

var rmCmd = &cobra.Command{
	Use:   "rm <id>",
	Short: "Remove a container (unmounts rootfs, deletes cgroup and metadata)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		st := state.DefaultStore()
		if err := runtime.RemoveContainer(st, args[0], rmForce); err != nil {
			return err
		}
		fmt.Println(args[0])
		return nil
	},
}

func init() {
	rmCmd.Flags().BoolVarP(&rmForce, "force", "f", false, "force removal of a running container (SIGKILL)")
	rootCmd.AddCommand(rmCmd)
}
```

- [ ] **Step 4: 构建 + vet + 测试**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build -o basalt . && go vet ./... && go test ./...'
```
Expected: 编译通过;测试 PASS。

- [ ] **Step 5: 端到端 — rm 清理 exited 容器,目录被删**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && id=$(sudo ./basalt run -d --image alpine:latest --name rmtest -- /bin/sh -c "echo bye") && sleep 1 && echo "--- before rm ---" && sudo ls -d /var/lib/basalt/containers/$id && echo "--- rm ---" && sudo ./basalt rm "$id" && echo "--- after rm ---" && (sudo ls -d /var/lib/basalt/containers/$id 2>&1 || echo "GOOD: container dir removed")'
```
Expected: rm 前目录存在;rm 后目录被删(打印 GOOD)。

- [ ] **Step 6: 端到端 — rm 拒绝 running 容器(除非 --force)**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && id=$(sudo ./basalt run -d --image alpine:latest --name rmrun -- /bin/sh -c "sleep 30") && echo "--- rm without force ---" && (sudo ./basalt rm "$id" 2>&1 || echo "GOOD: refused running") && echo "--- rm --force ---" && sudo ./basalt rm -f "$id" && sleep 1 && (sudo ls -d /var/lib/basalt/containers/$id 2>&1 || echo "GOOD: force-removed")'
```
Expected: 不带 -f 拒绝(GOOD: refused);带 -f SIGKILL 并删除(GOOD: force-removed)。

- [ ] **Step 7: 端到端 — rm 后无残留 overlay 挂载**

```
limactl shell basalt -- bash -lc 'echo "--- leftover overlay mounts? ---" && (mount | grep -E "overlay on /var/lib/basalt/containers" || echo "GOOD: no leftover overlay mounts")'
```
Expected: 无残留容器 overlay 挂载。

- [ ] **Step 8: 提交**

```
cd /Users/hejw/basalt && git add internal/runtime/remove.go internal/cgroups/cgroups.go cmd/rm.go && git -c user.name="basalt" -c user.email="dev@basalt.local" commit -m "feat: add rm command; cleanup overlay/cgroup/dir on removal"
```

---

## Task 9: exec 命令(进入运行中的容器)

**Files:**
- Create: `internal/runtime/exec.go`
- Create: `cmd/exec.go`

exec 用 nsenter 进入目标容器全部 namespace 后执行命令。Go 原生 setns 多 namespace 较复杂(fork 时机),M4 务实做法:**调用系统 `nsenter` 命令**(util-linux 自带,VM 内已确认有)。这是合理工程取舍(类似网络里程碑对 iptables 的处理)。

- [ ] **Step 1: 写 ExecInContainer 实现**

创建 `/Users/hejw/basalt/internal/runtime/exec.go`:

```go
package runtime

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"

	"github.com/hejw/basalt/internal/state"
)

// ExecInContainer runs a command inside a running container's namespaces by
// shelling out to nsenter against the container's PID. nsenter (from util-linux)
// joins the target's mount/UTS/IPC/PID namespaces and executes the command.
func ExecInContainer(st *state.Store, id string, args []string) error {
	c, err := st.Load(id)
	if err != nil {
		return err
	}
	if err := st.Reconcile(c); err != nil {
		return err
	}
	if c.Status != state.StatusRunning {
		return fmt.Errorf("container %q is not running (status %q)", id, c.Status)
	}
	if len(args) == 0 {
		return fmt.Errorf("exec requires a command")
	}

	// nsenter -t <pid> -m -u -i -p -- <cmd...>
	nsenterArgs := []string{
		"-t", strconv.Itoa(c.PID),
		"-m", "-u", "-i", "-p",
		"--",
	}
	nsenterArgs = append(nsenterArgs, args...)

	cmd := exec.Command("nsenter", nsenterArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
```

- [ ] **Step 2: 写 exec 命令**

创建 `/Users/hejw/basalt/cmd/exec.go`:

```go
package cmd

import (
	"github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/state"
	"github.com/spf13/cobra"
)

var execCmd = &cobra.Command{
	Use:   "exec <id> -- COMMAND [ARG...]",
	Short: "Run a command inside a running container",
	Args:  cobra.MinimumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		st := state.DefaultStore()
		id := args[0]
		return runtime.ExecInContainer(st, id, args[1:])
	},
}

func init() {
	rootCmd.AddCommand(execCmd)
}
```

- [ ] **Step 3: 构建 + 测试**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build -o basalt . && go test ./...'
```
Expected: 编译通过;测试 PASS。

- [ ] **Step 4: 端到端 — exec 进入运行容器看到隔离视图**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && id=$(sudo ./basalt run -d --image alpine:latest --hostname exectest -- /bin/sh -c "sleep 30") && sleep 1 && echo "--- exec hostname ---" && sudo ./basalt exec "$id" -- /bin/hostname && echo "--- exec os-release ---" && sudo ./basalt exec "$id" -- /bin/cat /etc/os-release | head -1 && sudo ./basalt rm -f "$id" >/dev/null'
```
Expected: hostname=exectest(UTS ns),os-release 是 Alpine(mount ns 的 rootfs)。证明 nsenter 进入了容器 namespace。

- [ ] **Step 5: 端到端 — exec 拒绝非运行容器**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && id=$(sudo ./basalt run --image alpine:latest --name execdone -- /bin/sh -c "true") && echo "--- exec on exited (should fail) ---" && (sudo ./basalt exec "$id" -- /bin/echo hi 2>&1 || echo "GOOD: refused non-running") && sudo ./basalt rm "$id" >/dev/null'
```
Expected: 对已退出容器 exec 报错(GOOD: refused non-running)。

- [ ] **Step 6: 提交**

```
cd /Users/hejw/basalt && git add internal/runtime/exec.go cmd/exec.go && git -c user.name="basalt" -c user.email="dev@basalt.local" commit -m "feat: add exec command via nsenter into container namespaces"
```

---

## Task 10: 完整生命周期端到端验证

**Files:** 无新代码(纯验证 + 清理残留)。

- [ ] **Step 1: 清理之前测试遗留的容器**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && for id in $(sudo ./basalt ps -a 2>/dev/null | tail -n +2 | awk "{print \$1}"); do sudo ./basalt rm -f "$id" 2>/dev/null; done; echo "--- ps -a ---"; sudo ./basalt ps -a'
```
Expected: 清理后 `ps -a` 只剩表头。

- [ ] **Step 2: 完整生命周期 run -d → ps → inspect → logs → exec → stop → rm**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && set -e
echo "=== 1. run -d ==="; id=$(sudo ./basalt run -d --image alpine:latest --name lifecycle --memory 64m -- /bin/sh -c "echo started; sleep 30"); echo "id=$id"
sleep 1
echo "=== 2. ps ==="; sudo ./basalt ps
echo "=== 3. inspect ==="; sudo ./basalt inspect "$id" | head -12
echo "=== 4. logs ==="; sudo ./basalt logs "$id"
echo "=== 5. exec ==="; sudo ./basalt exec "$id" -- /bin/hostname
echo "=== 6. stop ==="; sudo ./basalt stop "$id"; sleep 1
echo "=== 7. ps -a ==="; sudo ./basalt ps -a | grep lifecycle
echo "=== 8. rm ==="; sudo ./basalt rm "$id"
echo "=== 9. ps -a (gone) ==="; sudo ./basalt ps -a
'
```
Expected: 完整走通——run 打印 id;ps 显示 running;inspect 显示元数据;logs 显示 "started";exec 显示 hostname;stop 后 ps -a 显示 stopped;rm 后 ps -a 只剩表头。

- [ ] **Step 3: 验证无残留(挂载 + cgroup + 目录)**

```
limactl shell basalt -- bash -lc 'echo "--- overlay ---"; (mount | grep "overlay on /var/lib/basalt/containers" || echo "GOOD: no overlay leftover"); echo "--- dirs ---"; (sudo find /var/lib/basalt/containers -mindepth 1 -maxdepth 1 -type d 2>/dev/null || echo "GOOD: no container dirs"); echo "--- cgroups ---"; (sudo find /sys/fs/cgroup/basalt -mindepth 1 -type d 2>/dev/null || echo "GOOD: no leftover cgroups")'
```
Expected: 全程清理干净——无残留 overlay、无容器目录、无残留 cgroup。

- [ ] **Step 4: 无 limit 前台 run 回归**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && sudo ./basalt run --image alpine:latest -- /bin/sh -c "echo foreground-ok"; echo "exit=$?"; for id in $(sudo ./basalt ps -a | tail -n +2 | awk "{print \$1}"); do sudo ./basalt rm -f "$id" >/dev/null; done; echo cleaned'
```
Expected: 前台 run 打印 foreground-ok,exit=0;之后清理干净。

- [ ] **Step 5: 全部单元测试最终确认**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build ./... && go vet ./... && go test ./...'
```
Expected: 编译通过;vet 无问题;state/runtime/image/cgroups 全部测试 PASS。

- [ ] **Step 6: 无新代码可提交**

Task 10 是纯验证。若验证中发现并修了 bug,按修复内容提交;否则无需提交。

---

## Self-Review 记录

**Spec coverage(spec 第 6.2、6.3 节):**
- config.json 落盘(id/name/image/cmd/status/pid/ports/mounts/cgroup/created_at/exit_code)→ Task 1 Container 模型 ✓(ports/mounts 预留 M5/M6)
- ps = 遍历 containers/ + 校验 pid → Task 5 ps + Task 2 reconcile ✓
- 状态对账 reconcile → Task 2 ✓(ps/inspect/stop/rm/exec 都调用)
- run/ps/stop/rm/logs/exec/inspect 七命令 → run(Task 4-5)、ps(Task 5)、inspect(Task 6)、logs(Task 6)、stop(Task 7)、rm(Task 8)、exec(Task 9)✓
- 后台运行 -d → Task 4(Setsid)+ Task 5(flag)✓

**关键架构转变:**
- 清理从 Run-exit 移到 rm:Task 4 Run 不再 defer cleanup;Task 8 rm 卸载 overlay/删 cgroup/删目录。Task 8 Step 7 + Task 10 Step 3 验证无残留。
- 容器持久:前台 run 退出后 status=exited 不删(ps -a 可见),Task 5 Step 4 验证。

**有意的范围(YAGNI / 留后续):**
- 用 name 引用容器未做——所有命令用 id,name 仅显示。可后续加 name→id 解析。
- exec 用系统 nsenter 命令(非 Go 原生 setns),工程取舍,已注明。VM 内 nsenter 已确认(M2 装了 util-linux + 基础镜像自带)。
- 后台脱离用 Setsid(非完整 double-fork);Setsid 让容器脱离 CLI 会话,CLI 退出后容器被 reparent 到 PID1 继续跑。
- stop 只 SIGTERM→SIGKILL,无自定义信号/超时 flag。
- ports/mounts 字段预留但 M4 不填(M5 网络、M6 卷填)。

**Placeholder scan:** 无 TBD/TODO;每步完整代码 + Expected。

**Type consistency:**
- `state.Container` 字段在 Task 1 定义,Task 4 构造、Task 5-9 读取,字段名一致。
- `state.Store` 方法 Save/Load/List/Remove(Task 1)、Reconcile(Task 2)在后续一致调用。
- `state.StatusRunning/Exited/Stopped/Created` 常量 Task 1 定义,后续一致引用。
- `runtime.Run(spec) (string, error)` Task 4 改签名,Task 5 适配。
- `runtime.ReadLogs(root,id)`(Task 3)、`StopContainer(st,id)`(Task 7)、`RemoveContainer(st,id,force)`(Task 8)、`ExecInContainer(st,id,args)`(Task 9)签名定义与调用一致。
- `cgroups.FromID(id) *Cgroup`(Task 8 Step 1 新增)供 rm 删除已有 cgroup,与 New 区分(不创建目录)。
- `openLogFile`/`logPath`/`ReadLogs`(Task 3)在 Task 4 detach 与 Task 6 logs 一致使用。
- `ContainerSpec.Name/Detach`(Task 4 加)、cmd/run.go(Task 5)填充。

**衔接说明:** M4 后容器是持久可管理对象,有完整生命周期命令。M5(网络)给 Run 加 veth/IP 并填 Container.IP/Ports;M6(卷)填 Container.Mounts。模型已预留字段。
