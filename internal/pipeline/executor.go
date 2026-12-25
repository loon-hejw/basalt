package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/state"
)

type StageResult struct {
	Name     string `json:"name"`
	ExitCode int    `json:"exit_code"`
	Status   string `json:"status"`
	LogFile  string `json:"log_file"`
}

type RunRecord struct {
	RunID     string        `json:"run_id"`
	Status    string        `json:"status"`
	Stages    []StageResult `json:"stages"`
	CreatedAt time.Time     `json:"created_at"`
}

type Executor struct {
	Policy         *policy.Policy
	Store          *state.Store
	Network        driver.NetworkPolicy
	Backend        driver.JobRunner
	Storage        string
	Stdout, Stderr io.Writer
}

func NewExecutor(st *state.Store, stdout, stderr io.Writer) Executor {
	return Executor{Store: st, Stdout: stdout, Stderr: stderr}
}

func (e Executor) Execute(p *Pipeline, keepWorkspace bool) error {
	return e.ExecuteContext(context.Background(), p, keepWorkspace)
}

func (e Executor) ExecuteContext(ctx context.Context, p *Pipeline, keepWorkspace bool) error {
	if err := safefs.WorkspaceTarget(p.WorkdirOrDefault()); err != nil {
		return err
	}
	if e.Backend == nil {
		b, err := local.Open(driver.Container, local.Options{StateRoot: e.Store.Root})
		if err != nil {
			return err
		}
		e.Backend = b
	}
	runID, err := id.NewShort()
	if err != nil {
		return err
	}
	runDir := filepath.Join(e.Store.Root, "pipelines", runID)
	workspace := filepath.Join(runDir, "workspace")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		return fmt.Errorf("create workspace: %w", err)
	}
	if !keepWorkspace {
		defer func() {
			if err := filetree.RemoveTree(workspace); err != nil {
				fmt.Fprintf(e.Stderr, "could not remove pipeline workspace %s: %v\n", workspace, err)
			}
		}()
	}
	if p.Context != "" {
		if err := copyTree(p.Context, workspace); err != nil {
			return fmt.Errorf("copy context into workspace: %w", err)
		}
		fmt.Fprintf(e.Stdout, "copied context %s into workspace\n", p.Context)
	}
	fmt.Fprintf(e.Stdout, "pipeline run %s (workspace %s)\n", runID, workspace)
	rec := RunRecord{RunID: runID, Status: "success", CreatedAt: time.Now().UTC()}
	for i, stage := range p.Stages {
		fmt.Fprintf(e.Stdout, "=== stage: %s ===\n", stage.Name)
		sr, err := e.runStage(ctx, p, stage, workspace, runDir, stageLogName(i, stage.Name))
		rec.Stages = append(rec.Stages, sr)
		if err != nil {
			rec.Status = "failed"
		}
		if saveErr := writeRunRecord(runDir, rec); saveErr != nil {
			return errors.Join(err, saveErr)
		}
		if err != nil {
			return err
		}
	}
	fmt.Fprintf(e.Stdout, "pipeline %s: success (%d stages)\n", runID, len(rec.Stages))
	return nil
}

func (e Executor) runStage(ctx context.Context, p *Pipeline, stage Stage, workspace, dir, logPath string) (result StageResult, err error) {
	result = StageResult{Name: stage.Name, LogFile: logPath, ExitCode: -1, Status: "failed"}
	if len(stage.Steps) == 0 {
		return result, fmt.Errorf("stage %q has no steps", stage.Name)
	}
	path := filepath.Join(dir, logPath)
	if err = os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return result, err
	}
	log, err := os.Create(path)
	if err != nil {
		return result, err
	}
	defer log.Close()
	spec := driver.Spec{
		CacheMounts: stage.CacheMounts, CacheProject: p.CacheProject, Mode: driver.ModeJob,
		Network: e.Network, Driver: e.Backend.Name(), Image: p.StageImage(stage),
		WorkingDir: p.WorkdirOrDefault(), Storage: e.Storage, Policy: e.Policy,
		Args: []string{p.StageShell(stage), "-c", strings.Join(stage.Steps, " && ")},
		Env:  stageEnv(stage),
	}
	if err = driver.ApplyPolicy(&spec); err != nil {
		return result, err
	}
	streams := driver.JobIO{WorkspaceDir: workspace, Stdout: io.MultiWriter(e.Stdout, log), Stderr: io.MultiWriter(e.Stderr, log)}
	if result.ExitCode, err = e.Backend.RunJob(ctx, spec, streams); err != nil {
		return result, fmt.Errorf("stage %q on %s: %w", stage.Name, e.Backend.Name(), err)
	}
	if result.ExitCode != 0 {
		return result, fmt.Errorf("stage %q failed (exit %d)", stage.Name, result.ExitCode)
	}
	result.Status = "success"
	return result, nil
}

func stageEnv(stage Stage) []string {
	env := make([]string, 0, len(stage.Env))
	for k, v := range stage.Env {
		env = append(env, k+"="+v)
	}
	return env
}

func sanitizeStage(name string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			return r
		}
		return '-'
	}, name)
}

func stageLogName(index int, name string) string {
	return filepath.Join("logs", fmt.Sprintf("%02d-%s.log", index, sanitizeStage(name)))
}

func writeRunRecord(runDir string, rec RunRecord) error {
	return storage.WriteJSON(filepath.Join(runDir, "run.json"), rec, 0755, 0644)
}
