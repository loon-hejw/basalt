# M10: Pipeline Context Copy-in + Pure-Entrypoint Run + Shared Layer GC — Implementation Plan

**Goal:** Let pipelines copy host source into the shared workspace, let `run` start an image's entrypoint with no command, and reclaim unreferenced content-addressed layers via `image prune`.

**Architecture:** Three independent slices on top of M9. (1) `internal/pipeline` gains a `Context` field + a pure `copyTree` helper + a pure `ResolveContext` path resolver; `cmd/pipeline.go` adds a `--context` flag and resolves the final absolute path before `Execute`. (2) `cmd/run.go` relaxes its arg gate and validates via a pure `validateRunArgs`; `internal/runtime` adds a defensive empty-args guard. (3) `internal/image.Store` gains `PruneLayers`; `cmd/image.go` adds an `image prune` subcommand.

**Tech Stack:** Go 1.22, cobra, spf13/cobra; tests are plain `go test` with temp dirs (no root). All build/test runs happen inside the Lima VM: `limactl shell basalt -- bash -lc '<cmd>'`.

**Spec:** `docs/specs/2026-06-11-m10-design.md`

---

## File Structure

- `internal/pipeline/pipeline.go` — add `Context` field to `Pipeline`; add pure `ResolveContext`.
- `internal/pipeline/copy.go` — new: `copyTree(src, dst string) error` recursive copy.
- `internal/pipeline/executor.go` — call `copyTree` into workspace when `p.Context != ""`.
- `internal/pipeline/copy_test.go` — new: `copyTree` tests.
- `internal/pipeline/pipeline_test.go` — add `ResolveContext` + `Context` parse tests.
- `cmd/pipeline.go` — add `--context` flag; resolve absolute path; set `p.Context`.
- `cmd/run.go` — `ArbitraryArgs`; call `validateRunArgs`.
- `cmd/run_test.go` — new: `validateRunArgs` tests.
- `internal/runtime/parent.go` — defensive guard: error if `spec.Args` empty after entrypoint merge.
- `internal/image/manifest.go` — add `PruneLayers`.
- `internal/image/prune_test.go` — new: `PruneLayers` tests.
- `cmd/image.go` — add `image prune` subcommand.
- `examples/go-ci/pipeline.yaml`, `examples/go-ci/README.md` — drop base64 scaffold, use `context:`.

---

## Task 1: `copyTree` recursive copy helper

**Files:**
- Create: `internal/pipeline/copy.go`
- Test: `internal/pipeline/copy_test.go`

- [ ] **Step 1: Write the failing test**

```go
package pipeline

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCopyTree(t *testing.T) {
	src := t.TempDir()
	// src/a.txt (0644), src/sub/b.sh (0755)
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("alpha"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "b.sh"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(t.TempDir(), "out")
	if err := copyTree(src, dst); err != nil {
		t.Fatalf("copyTree: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(dst, "a.txt"))
	if err != nil || string(got) != "alpha" {
		t.Errorf("a.txt = %q, %v", got, err)
	}
	info, err := os.Stat(filepath.Join(dst, "sub", "b.sh"))
	if err != nil {
		t.Fatalf("stat b.sh: %v", err)
	}
	if info.Mode().Perm() != 0755 {
		t.Errorf("b.sh perm = %o, want 0755", info.Mode().Perm())
	}
	gotb, err := os.ReadFile(filepath.Join(dst, "sub", "b.sh"))
	if err != nil || string(gotb) != "#!/bin/sh\n" {
		t.Errorf("b.sh = %q, %v", gotb, err)
	}
}

func TestCopyTreeMissingSrc(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "out")
	if err := copyTree(filepath.Join(t.TempDir(), "nope"), dst); err == nil {
		t.Error("expected error for missing src")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/pipeline/ -run TestCopyTree -v'`
Expected: FAIL — `undefined: copyTree`.

- [ ] **Step 3: Write minimal implementation**

```go
package pipeline

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// copyTree recursively copies the directory tree at src into dst, creating dst
// and intermediate directories. Regular files are copied with their permission
// bits preserved. Symlinks are dereferenced and copied as regular files; other
// non-regular entries (devices, sockets) are skipped. src must be a directory.
func copyTree(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("stat context %s: %w", src, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("context %s is not a directory", src)
	}
	return filepath.Walk(src, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if fi.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		if !fi.Mode().IsRegular() {
			// filepath.Walk does not follow symlinks; stat to dereference.
			resolved, serr := os.Stat(path)
			if serr != nil || !resolved.Mode().IsRegular() {
				return nil // skip symlink-to-dir/special and unreadable entries
			}
			fi = resolved
		}
		return copyFile(path, target, fi.Mode().Perm())
	})
}

func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
```

- [ ] **Step 4: Run test to verify it passes**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/pipeline/ -run TestCopyTree -v'`
Expected: PASS (both `TestCopyTree` and `TestCopyTreeMissingSrc`).

- [ ] **Step 5: Commit**

```bash
git add internal/pipeline/copy.go internal/pipeline/copy_test.go
git commit -m "feat(pipeline): add copyTree recursive copy helper for context copy-in"
```

---

## Task 2: `Pipeline.Context` field + `ResolveContext` path resolver

**Files:**
- Modify: `internal/pipeline/pipeline.go`
- Test: `internal/pipeline/pipeline_test.go`

- [ ] **Step 1: Write the failing test** (append to `pipeline_test.go`)

```go
func TestParseContext(t *testing.T) {
	p, err := Parse([]byte("context: ./app\nstages:\n  - name: s\n    steps:\n      - echo hi\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.Context != "./app" {
		t.Errorf("Context = %q, want ./app", p.Context)
	}
}

func TestResolveContext(t *testing.T) {
	// flag overrides yaml
	if got := ResolveContext("/proj", "flagdir", "yamldir"); got != "/proj/flagdir" {
		t.Errorf("flag override = %q, want /proj/flagdir", got)
	}
	// yaml used when flag empty
	if got := ResolveContext("/proj", "", "src"); got != "/proj/src" {
		t.Errorf("yaml = %q, want /proj/src", got)
	}
	// absolute stays absolute
	if got := ResolveContext("/proj", "/abs/ctx", ""); got != "/abs/ctx" {
		t.Errorf("abs = %q, want /abs/ctx", got)
	}
	// both empty -> empty (no injection)
	if got := ResolveContext("/proj", "", ""); got != "" {
		t.Errorf("empty = %q, want empty", got)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/pipeline/ -run "TestParseContext|TestResolveContext" -v'`
Expected: FAIL — `p.Context` undefined field and `undefined: ResolveContext`.

- [ ] **Step 3: Add the field and resolver to `pipeline.go`**

Add `Context` to the `Pipeline` struct (after `Shell`):

```go
type Pipeline struct {
	Image   string  `yaml:"image"`   // default image for stages that don't override
	Workdir string  `yaml:"workdir"` // container working dir; defaults to /workspace
	Shell   string  `yaml:"shell"`   // default shell for stages that don't override
	Context string  `yaml:"context"` // host source dir copied into the workspace; empty means none
	Stages  []Stage `yaml:"stages"`
}
```

Add the resolver (after `WorkdirOrDefault`):

```go
// ResolveContext picks the effective context dir (flag wins over yaml), then
// resolves it against yamlDir if relative. Returns "" when both are empty,
// meaning no context is injected. Pure: does not touch the filesystem.
func ResolveContext(yamlDir, flagCtx, yamlCtx string) string {
	ctx := yamlCtx
	if flagCtx != "" {
		ctx = flagCtx
	}
	if ctx == "" {
		return ""
	}
	if filepath.IsAbs(ctx) {
		return filepath.Clean(ctx)
	}
	return filepath.Join(yamlDir, ctx)
}
```

Add `"path/filepath"` to the imports of `pipeline.go`.

- [ ] **Step 4: Run test to verify it passes**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/pipeline/ -run "TestParseContext|TestResolveContext" -v'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/pipeline/pipeline.go internal/pipeline/pipeline_test.go
git commit -m "feat(pipeline): add Context field and ResolveContext path resolver"
```

---

## Task 3: Wire copy-in into `Execute`

**Files:**
- Modify: `internal/pipeline/executor.go`

- [ ] **Step 1: Add the copy-in step in `Execute`**

In `executor.go`, after the workspace is created (after the `os.MkdirAll(workspace, 0755)` block, before the `fmt.Printf("pipeline run ...")` line), insert:

```go
	if p.Context != "" {
		if err := copyTree(p.Context, workspace); err != nil {
			return fmt.Errorf("copy context into workspace: %w", err)
		}
		fmt.Printf("copied context %s into workspace\n", p.Context)
	}
```

(No new imports — `fmt` is already imported.)

- [ ] **Step 2: Verify the package still builds and existing tests pass**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build ./... && go test ./internal/pipeline/ -v'`
Expected: PASS (all existing pipeline tests + Task 1/2 tests). `Execute`'s container path is exercised end-to-end in Task 8, not here (it needs root + namespaces).

- [ ] **Step 3: Commit**

```bash
git add internal/pipeline/executor.go
git commit -m "feat(pipeline): copy host context into workspace before stages run"
```

---

## Task 4: `--context` flag in `cmd/pipeline.go`

**Files:**
- Modify: `cmd/pipeline.go`

- [ ] **Step 1: Add the flag and resolution logic**

Rewrite `cmd/pipeline.go` to add the flag, resolve the absolute context against the yaml file's directory, and set it on `p` before `Execute`:

```go
package cmd

import (
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/pipeline"
	"github.com/spf13/cobra"
)

var pipelineContext string

var pipelineCmd = &cobra.Command{
	Use:   "pipeline",
	Short: "Run CI pipelines",
}

var pipelineRunCmd = &cobra.Command{
	Use:   "run <file.yaml>",
	Short: "Run a pipeline defined in a YAML file",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		yamlPath := args[0]
		data, err := os.ReadFile(yamlPath)
		if err != nil {
			return err
		}
		p, err := pipeline.Parse(data)
		if err != nil {
			return err
		}
		absYaml, err := filepath.Abs(yamlPath)
		if err != nil {
			return err
		}
		p.Context = pipeline.ResolveContext(filepath.Dir(absYaml), pipelineContext, p.Context)
		return pipeline.Execute(p)
	},
}

func init() {
	pipelineRunCmd.Flags().StringVar(&pipelineContext, "context", "", "host source dir copied into the workspace (overrides the yaml context: field)")
	pipelineCmd.AddCommand(pipelineRunCmd)
	rootCmd.AddCommand(pipelineCmd)
}
```

- [ ] **Step 2: Verify build**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build ./... && go vet ./cmd/...'`
Expected: builds clean, no vet errors.

- [ ] **Step 3: Commit**

```bash
git add cmd/pipeline.go
git commit -m "feat(cmd): add pipeline run --context flag (overrides yaml context:)"
```

---

## Task 5: Pure-entrypoint `run` — CLI arg gate

**Files:**
- Modify: `cmd/run.go`
- Test: `cmd/run_test.go`

- [ ] **Step 1: Write the failing test**

```go
package cmd

import "testing"

func TestValidateRunArgs(t *testing.T) {
	// no command and no image -> error
	if err := validateRunArgs(nil, ""); err == nil {
		t.Error("expected error for no command and no image")
	}
	// no command but image present -> ok (entrypoint will be used)
	if err := validateRunArgs(nil, "nginx:latest"); err != nil {
		t.Errorf("no-command+image should be ok, got %v", err)
	}
	// command present, no image -> ok (host rootfs)
	if err := validateRunArgs([]string{"echo", "hi"}, ""); err != nil {
		t.Errorf("command+no-image should be ok, got %v", err)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./cmd/ -run TestValidateRunArgs -v'`
Expected: FAIL — `undefined: validateRunArgs`.

- [ ] **Step 3: Implement and wire it**

In `cmd/run.go`, change `Args: cobra.MinimumNArgs(1)` to `Args: cobra.ArbitraryArgs`. Add the validator and call it at the top of `RunE` (before parsing ports):

```go
// validateRunArgs rejects the one impossible combination: no command and no
// image to take an entrypoint from. With an image, an empty command falls back
// to the image's entrypoint+cmd (applied in runtime.Run).
func validateRunArgs(args []string, imageRef string) error {
	if len(args) == 0 && imageRef == "" {
		return fmt.Errorf("no command given and no --image to take an entrypoint from")
	}
	return nil
}
```

In `RunE`, as the first statement:

```go
		if err := validateRunArgs(args, runImage); err != nil {
			return err
		}
```

(`fmt` is already imported in `run.go`.)

- [ ] **Step 4: Run test to verify it passes**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./cmd/ -run TestValidateRunArgs -v && go build ./...'`
Expected: PASS and clean build.

- [ ] **Step 5: Commit**

```bash
git add cmd/run.go cmd/run_test.go
git commit -m "feat(cmd): allow run with no command, falling back to image entrypoint"
```

---

## Task 6: Defensive empty-args guard in runtime

**Files:**
- Modify: `internal/runtime/parent.go`

- [ ] **Step 1: Add the guard**

In `parent.go`, immediately after the `if spec.Image != "" { ... }` block closes (after the line `}` that ends the image block around line 136, before the cgroup section `var cg *cgroups.Cgroup`), insert:

```go
	if len(spec.Args) == 0 {
		return "", fmt.Errorf("no command to run: image %q has no entrypoint or cmd; specify a command", spec.Image)
	}
```

This catches the case where `--image` is set but the image manifest has no entrypoint/cmd, preventing an exec of an empty command. (`fmt` is already imported.)

- [ ] **Step 2: Verify build and existing tests**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build ./... && go test ./internal/runtime/...'`
Expected: builds clean; existing runtime tests pass (this guard is verified end-to-end/manually in Task 8, since reaching it requires root + a mounted image).

- [ ] **Step 3: Commit**

```bash
git add internal/runtime/parent.go
git commit -m "fix(runtime): error clearly when no command and image has no entrypoint"
```

---

## Task 7: `image prune` — `PruneLayers` + CLI

**Files:**
- Modify: `internal/image/manifest.go`
- Modify: `cmd/image.go`
- Test: `internal/image/prune_test.go`

- [ ] **Step 1: Write the failing test**

```go
package image

import (
	"os"
	"path/filepath"
	"testing"
)

// writeLayer creates layers/sha256/<hex>/file with the given bytes.
func writeLayer(t *testing.T, s *Store, hex string, data []byte) {
	t.Helper()
	dir := s.LayerPath(hex)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), data, 0644); err != nil {
		t.Fatal(err)
	}
}

func TestPruneLayers(t *testing.T) {
	s := NewStore(t.TempDir())

	// shared layer used by both images; each image has one unique layer.
	writeLayer(t, s, "shared", []byte("shared-data"))
	writeLayer(t, s, "uniqA", []byte("a"))
	writeLayer(t, s, "uniqB", []byte("bb"))
	// orphan layer not referenced by any manifest.
	writeLayer(t, s, "orphan", []byte("orphan-bytes"))

	if err := s.WriteImageManifest(ImageManifest{
		Name: "a", Tag: "latest", Layers: []string{"sha256:shared", "sha256:uniqA"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteImageManifest(ImageManifest{
		Name: "b", Tag: "latest", Layers: []string{"sha256:shared", "sha256:uniqB"},
	}); err != nil {
		t.Fatal(err)
	}

	// Remove image b; its manifest is gone but layers remain on disk.
	if err := s.RemoveImage("b", "latest"); err != nil {
		t.Fatal(err)
	}

	removed, freed, err := s.PruneLayers()
	if err != nil {
		t.Fatalf("PruneLayers: %v", err)
	}

	// Expect uniqB and orphan removed; shared and uniqA kept.
	gotRemoved := map[string]bool{}
	for _, r := range removed {
		gotRemoved[r] = true
	}
	if !gotRemoved["uniqB"] || !gotRemoved["orphan"] {
		t.Errorf("removed = %v, want uniqB and orphan", removed)
	}
	if gotRemoved["shared"] || gotRemoved["uniqA"] {
		t.Errorf("removed referenced layers: %v", removed)
	}
	if freed <= 0 {
		t.Errorf("freed = %d, want > 0", freed)
	}
	if _, err := os.Stat(s.LayerPath("shared")); err != nil {
		t.Errorf("shared layer should be kept: %v", err)
	}
	if _, err := os.Stat(s.LayerPath("uniqB")); !os.IsNotExist(err) {
		t.Errorf("uniqB layer should be gone, stat err = %v", err)
	}
}

func TestPruneLayersNoLayersDir(t *testing.T) {
	s := NewStore(t.TempDir())
	removed, freed, err := s.PruneLayers()
	if err != nil {
		t.Fatalf("PruneLayers on empty store: %v", err)
	}
	if len(removed) != 0 || freed != 0 {
		t.Errorf("expected empty result, got removed=%v freed=%d", removed, freed)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/image/ -run TestPruneLayers -v'`
Expected: FAIL — `s.PruneLayers undefined`.

- [ ] **Step 3: Implement `PruneLayers` in `manifest.go`**

Append to `internal/image/manifest.go`:

```go
// PruneLayers deletes content-addressed layer directories under
// layers/sha256 that are not referenced by any image manifest. It returns the
// diffID hexes removed and the total bytes reclaimed. A missing layers dir is
// not an error.
func (s *Store) PruneLayers() (removed []string, freed int64, err error) {
	imgs, err := s.ListImages()
	if err != nil {
		return nil, 0, err
	}
	inUse := map[string]bool{}
	for _, m := range imgs {
		for _, diffID := range m.Layers {
			inUse[layerHex(diffID)] = true
		}
	}

	layersDir := filepath.Join(s.Root, "layers", "sha256")
	entries, rerr := os.ReadDir(layersDir)
	if rerr != nil {
		if os.IsNotExist(rerr) {
			return nil, 0, nil
		}
		return nil, 0, rerr
	}
	for _, e := range entries {
		if !e.IsDir() || inUse[e.Name()] {
			continue
		}
		dir := filepath.Join(layersDir, e.Name())
		size, derr := dirSize(dir)
		if derr != nil {
			return removed, freed, derr
		}
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			return removed, freed, rmErr
		}
		removed = append(removed, e.Name())
		freed += size
	}
	return removed, freed, nil
}

// layerHex strips a leading "sha256:" (or any "alg:") prefix from a diffID.
func layerHex(diffID string) string {
	if i := strings.Index(diffID, ":"); i >= 0 {
		return diffID[i+1:]
	}
	return diffID
}

// dirSize sums the sizes of all regular files under dir.
func dirSize(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		total += info.Size()
		return nil
	})
	return total, err
}
```

Add `"strings"` to the imports of `manifest.go` (`fs`, `os`, `filepath` are already imported).

- [ ] **Step 4: Run test to verify it passes**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go test ./internal/image/ -run TestPruneLayers -v'`
Expected: PASS (both `TestPruneLayers` and `TestPruneLayersNoLayersDir`).

- [ ] **Step 5: Add the `image prune` subcommand**

In `cmd/image.go`, add the command and register it in `init()`:

```go
var imagePruneCmd = &cobra.Command{
	Use:   "prune",
	Short: "Remove layers not referenced by any image",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		store := image.DefaultStore()
		removed, freed, err := store.PruneLayers()
		if err != nil {
			return err
		}
		fmt.Printf("Removed %d layer(s), reclaimed %.1f MB\n", len(removed), float64(freed)/(1024*1024))
		return nil
	},
}
```

In `init()`, add `imageCmd.AddCommand(imagePruneCmd)` next to the existing `imageCmd.AddCommand(imageImportCmd)`.

- [ ] **Step 6: Run full image package tests + build**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build ./... && go test ./internal/image/...'`
Expected: clean build, all image tests pass.

- [ ] **Step 7: Commit**

```bash
git add internal/image/manifest.go internal/image/prune_test.go cmd/image.go
git commit -m "feat(image): add PruneLayers and image prune command for shared-layer GC"
```

---

## Task 8: Update `examples/go-ci` to use context; end-to-end verify

**Files:**
- Modify: `examples/go-ci/pipeline.yaml`
- Modify: `examples/go-ci/README.md`

- [ ] **Step 1: Rewrite `examples/go-ci/pipeline.yaml`**

Drop the base64 `scaffold` stage. The context dir must contain both `app/` and `Dockerfile`. The repo has `examples/go-ci/app/` and `examples/go-ci/Dockerfile`, so the context is `examples/go-ci` itself — but that also contains `pipeline.yaml` and `README.md`, which is harmless to copy. Set `context: .` (relative to the yaml's own directory):

```yaml
# basalt CI example: build + test a Go app, then build a container image
# with kaniko — all as ordered pipeline stages sharing one workspace.
#
# Run (build-only, no registry needed):
#   sudo basalt pull golang:alpine
#   sudo basalt pull gcr.io/kaniko-project/executor:debug
#   sudo basalt pipeline run examples/go-ci/pipeline.yaml
#
# The workspace is seeded from `context:` (this directory), so app/ and
# Dockerfile are present without any scaffold step. Override the source dir
# with `--context <dir>` on the command line.
#
# To actually PUSH to a registry, see README.md.

image: golang:alpine          # default image for the build/test stages
workdir: /workspace
shell: /bin/sh
context: .                    # copy this dir (app/ + Dockerfile) into the workspace

stages:
  - name: build               # image PATH provides `go`; /dev/null is present
    steps:
      - cd app && GOTOOLCHAIN=local GOPROXY=off CGO_ENABLED=0 go build -o /workspace/app-bin .
      - ls -l /workspace/app-bin
      - /workspace/app-bin

  - name: test
    steps:
      - cd app && GOTOOLCHAIN=local GOPROXY=off go test -v ./...

  - name: image               # kaniko has no /bin/sh -> use its busybox shell
    image: gcr.io/kaniko-project/executor:debug
    shell: /busybox/sh
    steps:
      - /kaniko/executor --context=/workspace --dockerfile=/workspace/Dockerfile --no-push --tarPath=/workspace/image.tar
      - ls -l /workspace/image.tar
```

- [ ] **Step 2: Update `examples/go-ci/README.md`**

Read the current README, then replace any description of the base64 `scaffold` stage with the `context:` mechanism: the workspace is seeded from the `context` directory (defaulting to the example dir), and `--context <dir>` overrides it. Remove instructions that reference decoding base64. Keep the push/registry section intact.

Run first: `limactl shell basalt -- bash -lc 'cat /Users/hejw/basalt/examples/go-ci/README.md'` then edit the scaffold-related prose only.

- [ ] **Step 3: End-to-end pipeline run (requires root + pulled images)**

Run:
```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build -o basalt . && sudo ./basalt pull golang:alpine && sudo ./basalt pull gcr.io/kaniko-project/executor:debug && sudo HTTPS_PROXY=http://192.168.5.2:10809 ./basalt pipeline run examples/go-ci/pipeline.yaml'
```
Expected: `copied context ... into workspace` line, then build/test/image stages all succeed, ending `pipeline <id>: success (3 stages)`. (Pull needs the proxy per project memory; if images already pulled, the pull is a no-op.)

- [ ] **Step 4: End-to-end pure-entrypoint run**

Run:
```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && sudo ./basalt run --image golang:alpine'
```
Expected: runs the image's default entrypoint/cmd (golang:alpine has no entrypoint and cmd is typically a shell; if it errors, it should be the clear `no command to run: image ... has no entrypoint or cmd` message — verify the message is the guard's, not a raw exec failure). Also verify `sudo ./basalt run` with no image errors with the CLI message.

- [ ] **Step 5: End-to-end prune**

Run:
```
limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && sudo ./basalt rmi gcr.io/kaniko-project/executor:debug && sudo ./basalt image prune && sudo ./basalt images'
```
Expected: `image prune` reports removed layers + reclaimed MB; `images` no longer lists kaniko; layers shared with remaining images are NOT removed (golang:alpine still works on a subsequent run).

- [ ] **Step 6: Commit**

```bash
git add examples/go-ci/pipeline.yaml examples/go-ci/README.md
git commit -m "docs(examples): use pipeline context: instead of base64 scaffold in go-ci"
```

---

## Task 9: Full test sweep + update project memory

**Files:**
- Modify: `/Users/hejw/.claude/projects/-Users-hejw-basalt/memory/project_milestones.md`

- [ ] **Step 1: Run the whole unit suite**

Run: `limactl shell basalt -- bash -lc 'cd /Users/hejw/basalt && go build ./... && go test ./...'`
Expected: all packages pass (root-requiring runtime/network integration paths may skip or pass per existing behavior; no new failures).

- [ ] **Step 2: Update milestones memory**

Append an `M10 已完成` entry to `project_milestones.md` summarizing: pipeline context copy-in (`context:` field + `--context` flag, copy-in semantics, no write-back), pure-entrypoint run (`run` ArbitraryArgs + image entrypoint fallback + empty-args guard), `image prune` shared-layer GC (rmi unchanged), and go-ci example now uses `context:`. Note known limitations: no ignore filter, no `--dry-run`, corrupt manifest could orphan-prune its layers. Mark M1–M10 complete.

- [ ] **Step 3: Commit the code (memory file is outside the repo, not committed)**

```bash
git status
# Confirm working tree clean aside from already-committed work; nothing to commit here unless stragglers remain.
```

---

## Self-Review Notes

- **Spec coverage:** Feature 1 → Tasks 1–4, 8. Feature 2 → Tasks 5–6, 8. Feature 3 → Task 7, 8. Examples → Task 8. Memory/limitations → Task 9. All spec sections mapped.
- **Type consistency:** `copyTree(src, dst string) error`, `copyFile`, `ResolveContext(yamlDir, flagCtx, yamlCtx string) string`, `Pipeline.Context`, `validateRunArgs(args []string, imageRef string) error`, `Store.PruneLayers() ([]string, int64, error)`, `layerHex`, `dirSize` — names used consistently across tasks and matching call sites.
- **Untestable-without-root guards** (Task 6 runtime guard, Execute container path) are explicitly verified end-to-end in Task 8 rather than via fabricated unit tests, since they require namespaces/root.
