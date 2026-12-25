package pipeline

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/state"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestParseAndDefaults(t *testing.T) {
	p, err := Parse([]byte("image: alpine:latest\nworkdir: /workspace\nshell: /busybox/sh\ncontext: ./app\nstages:\n  - name: build\n    image: golang:latest\n    steps:\n      - go build -o app .\n  - name: test\n    shell: /bin/bash\n    env:\n      DOCKER_CONFIG: /workspace/.docker\n    steps:\n      - ./app --version\n      - echo done\n"))
	must(t, err)
	if p.Image != "alpine:latest" || p.Workdir != "/workspace" || p.Shell != "/busybox/sh" || p.Context != "./app" || len(p.Stages) != 2 {
		t.Fatalf("unexpected pipeline: %+v", p)
	}
	if p.Stages[0].Name != "build" || p.Stages[0].Image != "golang:latest" || len(p.Stages[0].Steps) != 1 || len(p.Stages[1].Steps) != 2 || p.Stages[1].Shell != "/bin/bash" || p.Stages[1].Env["DOCKER_CONFIG"] != "/workspace/.docker" {
		t.Fatalf("unexpected stages: %+v", p.Stages)
	}
	for _, bad := range []string{"image: alpine:latest\n", "image: [unclosed"} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("expected parse error for %q", bad)
		}
	}
	if (&Pipeline{}).StageShell(Stage{}) != "/bin/sh" || (&Pipeline{Shell: "/busybox/sh"}).StageShell(Stage{}) != "/busybox/sh" || (&Pipeline{Shell: "/busybox/sh"}).StageShell(Stage{Shell: "/bin/bash"}) != "/bin/bash" {
		t.Error("StageShell mismatch")
	}
	if (&Pipeline{Image: "alpine:latest"}).StageImage(Stage{}) != "alpine:latest" || (&Pipeline{Image: "alpine:latest"}).StageImage(Stage{Image: "golang:latest"}) != "golang:latest" {
		t.Error("StageImage mismatch")
	}
	if (&Pipeline{}).WorkdirOrDefault() != "/workspace" || (&Pipeline{Workdir: "/build"}).WorkdirOrDefault() != "/build" {
		t.Error("WorkdirOrDefault mismatch")
	}
	t.Setenv("HTTPS_PROXY", "http://proxy:1")
	env := stageEnv(Stage{Env: map[string]string{"DOCKER_CONFIG": "/workspace/.docker"}})
	if slices.Contains(env, "HTTPS_PROXY=http://proxy:1") || !slices.Contains(env, "DOCKER_CONFIG=/workspace/.docker") {
		t.Errorf("stageEnv = %v", env)
	}
	for _, tc := range []struct{ flag, yml, want string }{
		{"flagdir", "yamldir", "/proj/flagdir"}, {"", "src", "/proj/src"}, {"/abs/ctx", "", "/abs/ctx"}, {"", "", ""},
	} {
		if got := ResolveContext("/proj", tc.flag, tc.yml); got != tc.want {
			t.Errorf("ResolveContext(%q,%q) = %q, want %q", tc.flag, tc.yml, got, tc.want)
		}
	}
}

func TestStageLogNameAndSanitize(t *testing.T) {
	if stageLogName(0, "build") != "logs/00-build.log" || stageLogName(11, "build") != "logs/11-build.log" || stageLogName(0, "build") == stageLogName(1, "build") {
		t.Error("stageLogName mismatch")
	}
	if sanitizeStage("my stage/x") != "my-stage-x" || strings.Contains(sanitizeStage("../etc"), "/") {
		t.Errorf("sanitizeStage unexpected: %q %q", sanitizeStage("my stage/x"), sanitizeStage("../etc"))
	}
}

type testJobs struct {
	driver.Backend
	run func(driver.Spec, driver.JobIO) (int, error)
}

func (testJobs) Name() string { return driver.Container }
func (t testJobs) RunJob(_ context.Context, s driver.Spec, j driver.JobIO) (int, error) {
	return t.run(s, j)
}

func TestExecutor(t *testing.T) {
	st := state.NewStore(t.TempDir())
	const workdir = "/build directory"
	p := &Pipeline{Workdir: workdir, Stages: []Stage{{Name: "build", Steps: []string{"pwd", "true"}}}}
	var output bytes.Buffer
	e := NewExecutor(st, &output, &output)
	ran := false
	e.Backend = testJobs{run: func(spec driver.Spec, streams driver.JobIO) (int, error) {
		if spec.WorkingDir != workdir || streams.WorkspaceDir == "" || !slices.Equal(spec.Args, []string{"/bin/sh", "-c", "pwd && true"}) {
			t.Fatalf("unexpected stage: %+v", spec)
		}
		ran = true
		return 0, nil
	}}
	must(t, e.Execute(p, false))
	runs, err := ListRuns(st.Root)
	if err != nil || len(runs) != 1 || runs[0].Status != "success" || !ran || len(runs[0].RunID) != 12 {
		t.Fatalf("run: %+v, ran=%v, err=%v", runs, ran, err)
	}
	p.Workdir = "relative"
	if err := e.Execute(p, false); err == nil {
		t.Fatal("accepted relative workdir")
	}

	for _, tc := range []struct {
		name string
		code int
		keep bool
	}{{"success", 0, false}, {"failed stage", 1, false}, {"keep workspace", 0, true}} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			e := NewExecutor(state.NewStore(root), io.Discard, io.Discard)
			var ws string
			e.Backend = testJobs{run: func(_ driver.Spec, streams driver.JobIO) (int, error) {
				ws = streams.WorkspaceDir
				dir := filepath.Join(ws, "modules")
				must(t, os.Mkdir(dir, 0700))
				must(t, os.WriteFile(filepath.Join(dir, "module"), []byte("ok"), 0444))
				must(t, os.Chmod(dir, 0555))
				t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
				_, err := io.WriteString(streams.Stdout, "stage output")
				return tc.code, err
			}}
			if err := e.Execute(&Pipeline{Stages: []Stage{{Name: "build", Steps: []string{"build"}}}}, tc.keep); (err != nil) != (tc.code != 0) {
				t.Fatalf("stage result: %v", err)
			}
			if tc.keep {
				if data, err := os.ReadFile(filepath.Join(ws, "modules", "module")); err != nil || string(data) != "ok" {
					t.Fatalf("kept workspace: %q, %v", data, err)
				}
			} else if _, err := os.Stat(ws); !os.IsNotExist(err) {
				t.Fatalf("workspace not removed: %v", err)
			}
			rec, err := LoadRun(root, filepath.Base(filepath.Dir(ws)))
			if err != nil || len(rec.Stages) != 1 {
				t.Fatalf("run record: %+v, %v", rec, err)
			}
			if log, err := ReadStageLog(root, rec.RunID, rec.Stages[0].LogFile); err != nil || string(log) != "stage output" {
				t.Fatalf("stage log: %q, %v", log, err)
			}
		})
	}
}

func TestCopyTree(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "out")
	must(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("alpha"), 0644))
	must(t, os.MkdirAll(filepath.Join(src, "sub"), 0755))
	must(t, os.WriteFile(filepath.Join(src, "sub", "b.sh"), []byte("#!/bin/sh\n"), 0755))
	must(t, os.Symlink("a.txt", filepath.Join(src, "link.txt")))
	must(t, copyTree(src, dst))

	if got, err := os.ReadFile(filepath.Join(dst, "a.txt")); err != nil || string(got) != "alpha" {
		t.Fatalf("a.txt = %q, %v", got, err)
	}
	if info, err := os.Stat(filepath.Join(dst, "sub", "b.sh")); err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("b.sh perm = %v, %v", info, err)
	}
	if info, err := os.Lstat(filepath.Join(dst, "link.txt")); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		t.Fatalf("link.txt mode = %v, %v", info, err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "link.txt")); err != nil || string(got) != "alpha" {
		t.Fatalf("link.txt = %q, %v", got, err)
	}
	if err := copyTree(filepath.Join(t.TempDir(), "nope"), dst); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("missing src err = %v", err)
	}
	// Out-of-context symlink must be rejected.
	src2, dst2 := t.TempDir(), t.TempDir()
	outside := filepath.Join(t.TempDir(), "fixture")
	must(t, os.WriteFile(outside, []byte("fixture"), 0600))
	must(t, os.Symlink(outside, filepath.Join(src2, "alias")))
	if err := copyTree(src2, dst2); err == nil {
		t.Fatal("accepted out-of-context link")
	}
	if _, err := os.Lstat(filepath.Join(dst2, "alias")); !os.IsNotExist(err) {
		t.Fatalf("unexpected copied entry: %v", err)
	}
}

func TestRunReaders(t *testing.T) {
	root := t.TempDir()
	seed := func(id string, created time.Time) {
		dir := filepath.Join(root, "pipelines", id)
		must(t, os.MkdirAll(dir, 0755))
		must(t, writeRunRecord(dir, RunRecord{RunID: id, Status: "success", Stages: []StageResult{{Name: "build", Status: "success", LogFile: "logs/00-build.log"}}, CreatedAt: created}))
	}
	if runs, err := ListRuns(root); err != nil || len(runs) != 0 {
		t.Fatalf("empty ListRuns = %v, %v", runs, err)
	}
	if _, err := LoadRun(root, "nope"); err == nil {
		t.Error("expected error loading missing run")
	}
	seed("older", time.Now().Add(-time.Hour))
	seed("newer", time.Now())
	must(t, os.MkdirAll(filepath.Join(root, "pipelines", "bad"), 0755))
	rec, err := LoadRun(root, "older")
	if err != nil || rec.RunID != "older" || len(rec.Stages) != 1 || rec.Stages[0].LogFile != "logs/00-build.log" {
		t.Fatalf("LoadRun = %+v, %v", rec, err)
	}
	runs, err := ListRuns(root)
	if err != nil || len(runs) != 2 || runs[0].RunID != "newer" || runs[1].RunID != "older" {
		t.Fatalf("ListRuns = %+v, %v", runs, err)
	}
	if data, err := ReadStageLog(root, "older", "logs/00-build.log"); err != nil || data != nil {
		t.Fatalf("missing log = %q, %v", data, err)
	}
	if data, err := ReadStageLog(root, "older", ""); err != nil || data != nil {
		t.Fatalf("empty rel = %q, %v", data, err)
	}
	logAbs := filepath.Join(root, "pipelines", "older", "logs", "00-build.log")
	must(t, os.MkdirAll(filepath.Dir(logAbs), 0755))
	must(t, os.WriteFile(logAbs, []byte("hello log"), 0644))
	if data, err := ReadStageLog(root, "older", "logs/00-build.log"); err != nil || string(data) != "hello log" {
		t.Fatalf("ReadStageLog = %q, %v", data, err)
	}
	for _, id := range []string{"", ".", "..", "../other", "nested/run", filepath.Join(root, "absolute")} {
		if _, err := LoadRun(root, id); err == nil || !strings.Contains(err.Error(), "invalid pipeline run ID") {
			t.Errorf("LoadRun(%q) = %v", id, err)
		}
		if _, err := ReadStageLog(root, id, ""); err == nil || !strings.Contains(err.Error(), "invalid pipeline run ID") {
			t.Errorf("ReadStageLog(%q) = %v", id, err)
		}
	}
	for _, log := range []string{".", "logs/..", "../other.log", filepath.Join(root, "absolute.log")} {
		if _, err := ReadStageLog(root, "legacy-run", log); err == nil || !strings.Contains(err.Error(), "invalid stage log path") {
			t.Errorf("ReadStageLog(log=%q) = %v", log, err)
		}
	}
}
