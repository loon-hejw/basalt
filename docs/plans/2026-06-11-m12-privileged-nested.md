# M12: `--privileged` Nested basalt Implementation Plan

**Goal:** Add a `run --privileged` flag that mounts `cgroup2` inside the container, so an image-based basalt container can host an inner basalt that uses cgroups (`--memory`/`--cpu`).

**Architecture:** basalt containers are already effectively privileged (no userns, no cap drop). A spike proved nested basalt works on a host-rootfs outer; the one gap is that an `--image` (pivoted) container has `/sys` as sysfs but no `cgroup2` under `/sys/fs/cgroup`. `--privileged` plumbs a `BASALT_PRIVILEGED=1` env var parent→child; `InitMain` then mounts `cgroup2` (idempotently) after the rootfs filesystems are set up. No cgroup-namespace isolation (deferred to M13).

**Tech Stack:** Go 1.22, Linux cgroup v2, syscall.Mount. All `go`/run commands execute inside the Lima VM: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && <cmd>'`. Container-executing paths need root → verified end-to-end (Task 3).

**Spec:** `docs/specs/2026-06-11-m12-privileged-nested-design.md`

---

## File Structure

- `internal/runtime/parent.go` — `ContainerSpec.Privileged bool`; append `BASALT_PRIVILEGED=1` in `buildInitCommand` when set.
- `cmd/run.go` — `--privileged` flag → `spec.Privileged`.
- `internal/runtime/rootfs_init.go` — `cgroup2Mounted(procMounts string) bool` (pure, testable) + `maybeMountCgroup2() error`; call the latter from `InitMain`.
- `internal/runtime/init.go` — invoke `maybeMountCgroup2()` after the rootfs/`else` filesystem block.
- `internal/runtime/parent_test.go` — extend with a privileged env-plumbing test.
- `internal/runtime/rootfs_init_test.go` — new: `cgroup2Mounted` table test.
- `README.md` — document `--privileged`.

---

## Task 1: `--privileged` flag, spec field, parent→child env

**Files:**
- Modify: `internal/runtime/parent.go` (ContainerSpec struct ~lines 22-41; env block in `buildInitCommand` ~lines 66-86)
- Modify: `cmd/run.go`
- Test: `internal/runtime/parent_test.go`

- [ ] **Step 1: Write the failing test** (append to `internal/runtime/parent_test.go`)

```go
func envHas(env []string, kv string) bool {
	for _, e := range env {
		if e == kv {
			return true
		}
	}
	return false
}

func TestBuildInitCommand_PrivilegedEnv(t *testing.T) {
	priv := buildInitCommand(ContainerSpec{Args: []string{"/bin/true"}, Privileged: true}, "", nil)
	if !envHas(priv.Env, "BASALT_PRIVILEGED=1") {
		t.Errorf("privileged: env missing BASALT_PRIVILEGED=1: %v", priv.Env)
	}
	plain := buildInitCommand(ContainerSpec{Args: []string{"/bin/true"}}, "", nil)
	if envHas(plain.Env, "BASALT_PRIVILEGED=1") {
		t.Errorf("non-privileged: env unexpectedly has BASALT_PRIVILEGED=1")
	}
}
```

(If an `envHas`/`envVal` helper already exists in the runtime test package, reuse it instead of redefining — check `internal/runtime/env_test.go`. If a duplicate name causes a compile error, rename this one or drop it.)

- [ ] **Step 2: Run test to verify it fails**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/runtime/ -run TestBuildInitCommand_PrivilegedEnv -v'`
Expected: build failure — `ContainerSpec` has no `Privileged` field.

- [ ] **Step 3: Add the field and env plumbing**

In `internal/runtime/parent.go`, add to the `ContainerSpec` struct (after the `Stderr io.Writer` field added in M11):
```go
	Privileged bool // mount cgroup2 in the container (enables nested basalt with --memory/--cpu)
```

In `buildInitCommand`, in the env-building block (next to the other `env = append(env, "BASALT_...")` lines, e.g. right after the `BASALT_WORKDIR` block), add:
```go
	if spec.Privileged {
		env = append(env, "BASALT_PRIVILEGED=1")
	}
```

- [ ] **Step 4: Run test to verify it passes**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/runtime/ -run TestBuildInitCommand -v'`
Expected: PASS.

- [ ] **Step 5: Wire the CLI flag**

In `cmd/run.go`: add a package var `runPrivileged bool` alongside the other `run*` vars; set `Privileged: runPrivileged` in the `runtime.ContainerSpec` literal; register the flag in `init()`:
```go
	runCmd.Flags().BoolVar(&runPrivileged, "privileged", false, "mount cgroup2 in the container so an inner basalt can use --memory/--cpu (nested)")
```

- [ ] **Step 6: Build + verify flag present**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build -o basalt . && ./basalt run --help 2>&1 | grep privileged'`
Expected: the `--privileged` line appears; clean build.

- [ ] **Step 7: Commit**

```bash
git add internal/runtime/parent.go internal/runtime/parent_test.go cmd/run.go
git commit -m "feat(runtime): add --privileged flag plumbed as BASALT_PRIVILEGED"
```

---

## Task 2: Mount cgroup2 inside the container when privileged

**Files:**
- Modify: `internal/runtime/rootfs_init.go` (add `cgroup2Mounted` + `maybeMountCgroup2`)
- Modify: `internal/runtime/init.go` (call `maybeMountCgroup2` after the rootfs/else block, ~line 83)
- Test: `internal/runtime/rootfs_init_test.go` (new)

- [ ] **Step 1: Write the failing test** (`internal/runtime/rootfs_init_test.go`, new file)

```go
package runtime

import "testing"

func TestCgroup2Mounted(t *testing.T) {
	// Present: a cgroup2 line on /sys/fs/cgroup.
	present := "proc /proc proc rw 0 0\ncgroup2 /sys/fs/cgroup cgroup2 rw,nosuid 0 0\nsysfs /sys sysfs rw 0 0\n"
	if !cgroup2Mounted(present) {
		t.Error("expected cgroup2Mounted=true when /sys/fs/cgroup is cgroup2")
	}
	// Absent: /sys/fs/cgroup not present as cgroup2.
	absent := "proc /proc proc rw 0 0\nsysfs /sys sysfs rw 0 0\n"
	if cgroup2Mounted(absent) {
		t.Error("expected cgroup2Mounted=false when no cgroup2 mount")
	}
	// Wrong fstype at the path must not count.
	wrong := "tmpfs /sys/fs/cgroup tmpfs rw 0 0\n"
	if cgroup2Mounted(wrong) {
		t.Error("expected cgroup2Mounted=false for non-cgroup2 fstype at the path")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/runtime/ -run TestCgroup2Mounted -v'`
Expected: build failure — `undefined: cgroup2Mounted`.

- [ ] **Step 3: Implement the helpers in `internal/runtime/rootfs_init.go`**

Ensure imports include `"os"`, `"strings"`, `"fmt"`, `"syscall"` (the file already uses `os`/`syscall`/`fmt`; add `"strings"` if missing).

```go
// cgroup2 is the in-container mount point for the unified cgroup hierarchy.
const cgroup2Dir = "/sys/fs/cgroup"

// cgroup2Mounted reports whether procMounts (the contents of /proc/mounts)
// already has a cgroup2 filesystem mounted at /sys/fs/cgroup.
func cgroup2Mounted(procMounts string) bool {
	for _, line := range strings.Split(procMounts, "\n") {
		f := strings.Fields(line)
		// fields: device mountpoint fstype options dump pass
		if len(f) >= 3 && f[1] == cgroup2Dir && f[2] == "cgroup2" {
			return true
		}
	}
	return false
}

// maybeMountCgroup2 mounts a cgroup2 filesystem at /sys/fs/cgroup when the
// container is privileged (BASALT_PRIVILEGED=1) and it is not already
// mounted. This fills the gap that otherwise blocks an inner basalt from
// creating cgroups inside an image-based (pivoted) container. Idempotent: a
// host-rootfs container already inherits the host cgroup2 mount and is skipped.
func maybeMountCgroup2() error {
	if os.Getenv("BASALT_PRIVILEGED") != "1" {
		return nil
	}
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return fmt.Errorf("read /proc/mounts: %w", err)
	}
	if cgroup2Mounted(string(data)) {
		return nil // already mounted (e.g. host-rootfs container)
	}
	if err := os.MkdirAll(cgroup2Dir, 0755); err != nil {
		return fmt.Errorf("mkdir %s: %w", cgroup2Dir, err)
	}
	if err := syscall.Mount("cgroup2", cgroup2Dir, "cgroup2", 0, ""); err != nil {
		return fmt.Errorf("mount cgroup2: %w", err)
	}
	return nil
}
```

- [ ] **Step 4: Run test to verify it passes**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/runtime/ -run TestCgroup2Mounted -v'`
Expected: PASS.

- [ ] **Step 5: Wire `maybeMountCgroup2` into `InitMain`**

In `internal/runtime/init.go`, after the `if rootfs != "" { ... } else { ... }` block (the block that ends ~line 83, right before the `// 4.` sync-wait comment), add:
```go
	if err := maybeMountCgroup2(); err != nil {
		return fmt.Errorf("mount cgroup2: %w", err)
	}
```
Placing it after both branches means it covers image containers (where it does the real mount) and host-rootfs containers (where the idempotent check skips).

- [ ] **Step 6: Build + full runtime tests**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build ./... && go test ./internal/runtime/'`
Expected: clean build; all runtime tests pass. (The actual mount needs root + a pivoted container → verified in Task 3.)

- [ ] **Step 7: Commit**

```bash
git add internal/runtime/rootfs_init.go internal/runtime/rootfs_init_test.go internal/runtime/init.go
git commit -m "feat(runtime): mount cgroup2 in privileged containers for nested basalt"
```

---

## Task 3: Build a basalt image and verify nesting end-to-end (Lima, root)

**Files:** none committed except possibly a helper script under `examples/` (optional). This task is verification.

- [ ] **Step 1: Build a fresh binary and a basalt:dev image**

The image = the already-pulled alpine rootfs (provides `/bin/sh`, `echo`) plus the basalt binary. Run:
```
limactl shell basalt -- bash -lc '
set -e
cd /Users/hejw/basalt
go build -o basalt .
# locate the alpine layer (single layer) to use as a base rootfs
ALPINE_DIFF=$(sudo python3 -c "import json;print(json.load(open(\"/var/lib/basalt/images/alpine/latest/manifest.json\"))[\"layers\"][0])")
ALPINE_HEX=${ALPINE_DIFF#sha256:}
BUILD=/tmp/lkdev-root
sudo rm -rf "$BUILD"; sudo mkdir -p "$BUILD"
sudo cp -a /var/lib/basalt/layers/sha256/$ALPINE_HEX/. "$BUILD"/
sudo mkdir -p "$BUILD/usr/local/bin"
sudo cp basalt "$BUILD/usr/local/bin/basalt"
sudo tar -C "$BUILD" -cf /tmp/basalt-dev.tar .
sudo ./basalt image import /tmp/basalt-dev.tar basalt:dev
sudo ./basalt images | grep basalt
'
```
Expected: `basalt  dev  ...` appears in `images`.

- [ ] **Step 2: Positive — nested run with `--privileged`**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && timeout 90 sudo ./basalt run --image basalt:dev --privileged -- /usr/local/bin/basalt run --network none --memory 32m -- echo NESTED_OK 2>&1 | tail -15'
```
Expected: prints `NESTED_OK`. (Inner runs on the outer container's alpine rootfs — no inner `--image` needed; `--memory 32m` exercises inner cgroup creation, which only works because `--privileged` mounted cgroup2.)

- [ ] **Step 3: Negative — same without `--privileged`**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && timeout 90 sudo ./basalt run --image basalt:dev -- /usr/local/bin/basalt run --network none --memory 32m -- echo SHOULD_NOT_REACH 2>&1 | tail -15'
```
Expected: the inner fails creating its cgroup (no cgroup2 in `/sys/fs/cgroup`); `SHOULD_NOT_REACH` is NOT printed and an inner error about cgroup/`memory.max`/`/sys/fs/cgroup` appears. This proves `--privileged` is the unlock.

- [ ] **Step 4: Confirm cgroup2 is actually mounted under privileged**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && timeout 60 sudo ./basalt run --image basalt:dev --privileged -- sh -c "grep cgroup2 /proc/mounts; ls /sys/fs/cgroup/cgroup.controllers" 2>&1 | tail -6'
```
Expected: a `cgroup2 /sys/fs/cgroup cgroup2 ...` line and `cgroup.controllers` listed.

- [ ] **Step 5: Regression — plain run unaffected**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && sudo ./basalt run --image alpine:latest -- echo PLAIN_OK 2>&1 | tail -3'
```
Expected: `PLAIN_OK`; no behavior change for non-privileged runs.

- [ ] **Step 6: Clean up the nested test containers**

```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && for id in $(sudo ./basalt ps -a | tail -n +2 | awk "{print \$1}"); do sudo ./basalt rm "$id" >/dev/null 2>&1; done; sudo ./basalt ps -a'
```
Expected: empty container list.

> Optional (overlay-on-overlay with inner `--image`): the spike already proved overlay+pivot nesting (host-outer + inner `--image`). To exercise overlay-on-overlay specifically, bake a tiny inner image into `basalt:dev`'s `/var/lib/basalt` before tarring and run the inner with `--image`. Skip unless the core e2e passes and time allows — not required for M12.

---

## Task 4: Document `--privileged` and final sweep

**Files:**
- Modify: `README.md`

- [ ] **Step 1: Add a `--privileged` note to README**

In `README.md`, under the run flags / commands area, add a short subsection (mirror the existing M10 feature sections) explaining: `run --privileged` mounts cgroup2 inside the container so an inner basalt can use `--memory`/`--cpu` (nested basalt); note the security tradeoff (the container can manipulate the host's cgroup hierarchy); default is off. Keep it to ~6 lines, consistent with the existing README voice.

- [ ] **Step 2: Full build + test sweep**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build ./... && go vet ./... && go test ./...'`
Expected: all packages pass, clean vet.

- [ ] **Step 3: Commit**

```bash
git add README.md
git commit -m "docs: document run --privileged for nested basalt"
```

---

## Self-Review Notes

- **Spec coverage:** `--privileged` flag + spec field → Task 1. parent→child env → Task 1. in-container cgroup2 mount (idempotent, post-pivot) → Task 2. e2e basalt image + positive/negative/regression → Task 3. Security note + docs → Task 4. cgroupns/delegation explicitly out of scope (M13) — no task, by design.
- **Type/name consistency:** `ContainerSpec.Privileged`, env key `BASALT_PRIVILEGED=1`, `cgroup2Mounted(procMounts string) bool`, `maybeMountCgroup2() error`, const `cgroup2Dir = "/sys/fs/cgroup"`, flag var `runPrivileged` — used consistently across tasks.
- **Root-free vs e2e:** Task 1 (env plumbing) and Task 2's `cgroup2Mounted` parser are unit-tested without root; the actual `syscall.Mount` and nested run require root and are verified in Task 3.
- **Idempotency:** host-rootfs containers already have cgroup2 at `/sys/fs/cgroup`; `cgroup2Mounted` detects it and `maybeMountCgroup2` skips, so privileged host-rootfs runs don't double-mount (regression-relevant).
