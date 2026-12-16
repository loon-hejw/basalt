package pipeline

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/state"
)

func TestStageLogName(t *testing.T) {
	if got := stageLogName(0, "build"); got != "logs/00-build.log" {
		t.Errorf("stageLogName(0,build) = %q, want logs/00-build.log", got)
	}
	if got := stageLogName(11, "build"); got != "logs/11-build.log" {
		t.Errorf("stageLogName(11,build) = %q, want logs/11-build.log", got)
	}
}

func TestSanitizeStage(t *testing.T) {
	if got := sanitizeStage("my stage/x"); got != "my-stage-x" {
		t.Errorf("sanitizeStage = %q, want my-stage-x", got)
	}
	// No path separators may survive (no traversal).
	if got := sanitizeStage("../etc"); got == ".." || got == "../etc" {
		t.Errorf("sanitizeStage(../etc) = %q must not contain separators", got)
	}
}

func TestStageLogNameCollisionDistinct(t *testing.T) {
	a := stageLogName(0, "build")
	b := stageLogName(1, "build")
	if a == b {
		t.Errorf("same name at different index must differ: %q == %q", a, b)
	}
}

func TestExecutorUsesLiteralWorkingDirectory(t *testing.T) {
	st := state.NewStore(t.TempDir())
	const workdir = "/build directory"
	p := &Pipeline{Workdir: workdir, Stages: []Stage{{Name: "build", Steps: []string{"pwd", "true"}}}}
	var output bytes.Buffer
	e := NewExecutor(st, &output, &output)
	ran := false
	e.Backend = testJobs{run: func(spec driver.Spec, streams driver.JobIO) (int, error) {
		if spec.WorkingDir != workdir || streams.WorkspaceDir == "" || !reflect.DeepEqual(spec.Args, []string{"/bin/sh", "-c", "pwd && true"}) {
			t.Fatalf("unexpected stage: %+v", spec)
		}
		ran = true
		return 0, nil
	}}
	if err := e.Execute(p, false); err != nil {
		t.Fatal(err)
	}
	runs, err := ListRuns(st.Root)
	if err != nil || len(runs) != 1 || runs[0].Status != "success" || !ran {
		t.Fatalf("run: %+v, ran: %v, %v", runs, ran, err)
	}
	if len(runs[0].RunID) != 12 {
		t.Fatalf("unexpected pipeline run ID %q", runs[0].RunID)
	}
	p.Workdir = "relative"
	if err := e.Execute(p, false); err == nil {
		t.Fatal("accepted relative workdir")
	}
}

func TestExecutorCleansReadOnlyWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		keep bool
	}{
		{"success", 0, false},
		{"failed stage", 1, false},
		{"keep workspace", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			e := NewExecutor(state.NewStore(root), io.Discard, io.Discard)
			var workspace string
			e.Backend = testJobs{run: func(_ driver.Spec, streams driver.JobIO) (int, error) {
				workspace = streams.WorkspaceDir
				dir := filepath.Join(workspace, "modules")
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "module"), []byte("ok"), 0444); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
				_, err := io.WriteString(streams.Stdout, "stage output")
				return tc.code, err
			}}
			p := &Pipeline{Stages: []Stage{{Name: "build", Steps: []string{"build"}}}}
			err := e.Execute(p, tc.keep)
			if (err != nil) != (tc.code != 0) {
				t.Fatalf("stage result: %v", err)
			}
			if tc.keep {
				if data, err := os.ReadFile(filepath.Join(workspace, "modules", "module")); err != nil || string(data) != "ok" {
					t.Fatalf("kept workspace: %q, %v", data, err)
				}
			} else if _, err := os.Stat(workspace); !os.IsNotExist(err) {
				t.Fatalf("workspace was not removed: %v", err)
			}
			rec, err := LoadRun(root, filepath.Base(filepath.Dir(workspace)))
			if err != nil || len(rec.Stages) != 1 {
				t.Fatalf("run record: %+v, %v", rec, err)
			}
			if log, err := ReadStageLog(root, rec.RunID, rec.Stages[0].LogFile); err != nil || string(log) != "stage output" {
				t.Fatalf("stage log: %q, %v", log, err)
			}
		})
	}
}

type testJobs struct {
	driver.Backend
	run func(driver.Spec, driver.JobIO) (int, error)
}

func (testJobs) Name() string { return driver.Container }
func (t testJobs) RunJob(ctx context.Context, s driver.Spec, j driver.JobIO) (int, error) {
	return t.run(s, j)
}
