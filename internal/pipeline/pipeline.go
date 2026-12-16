// Package pipeline parses and executes a simple CI pipeline: ordered stages,
// each run in a container, sharing a workspace directory.
package pipeline

import (
	"fmt"
	"path/filepath"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/safefs"
	"gopkg.in/yaml.v3"
)

// Pipeline is a parsed pipeline definition.
type Pipeline struct {
	CacheProject string  `yaml:"cache_project"`
	Policy       string  `yaml:"policy"`
	Image        string  `yaml:"image"`   // default image for stages that don't override
	Workdir      string  `yaml:"workdir"` // container working dir; defaults to /workspace
	Shell        string  `yaml:"shell"`   // default shell for stages that don't override
	Context      string  `yaml:"context"` // host source dir copied into the workspace; empty means none
	Stages       []Stage `yaml:"stages"`
}

// Stage is one ordered phase of the pipeline.
type Stage struct {
	CacheMounts []cachemount.Mount `yaml:"cache_mounts"`
	Name        string             `yaml:"name"`
	Image       string             `yaml:"image"` // optional; overrides Pipeline.Image
	Shell       string             `yaml:"shell"` // optional; overrides Pipeline.Shell
	Env         map[string]string  `yaml:"env"`   // optional; explicit env injected into the stage
	Steps       []string           `yaml:"steps"`
}

// defaultWorkdir is used when the pipeline does not specify one.
const defaultWorkdir = "/workspace"

// defaultShell wraps stage steps when neither stage nor pipeline sets one.
const defaultShell = "/bin/sh"

// Parse decodes a pipeline YAML document. It requires at least one stage.
func Parse(data []byte) (*Pipeline, error) {
	var p Pipeline
	if err := yaml.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("parse pipeline yaml: %w", err)
	}
	if len(p.Stages) == 0 {
		return nil, fmt.Errorf("pipeline has no stages")
	}
	if err := safefs.WorkspaceTarget(p.Workdir); err != nil {
		return nil, err
	}
	for _, s := range p.Stages {
		if err := cachemount.Validate(p.CacheProject, s.CacheMounts); err != nil {
			return nil, fmt.Errorf("stage %s: %w", s.Name, err)
		}
	}
	return &p, nil
}

// StageImage returns the image a stage should use: its own override if set,
// otherwise the pipeline default.
func (p *Pipeline) StageImage(s Stage) string {
	if s.Image != "" {
		return s.Image
	}
	return p.Image
}

// StageShell returns the shell wrapping a stage's steps: stage override, else
// pipeline default, else /bin/sh. Shell-less images (kaniko ships /busybox/sh)
// set this per stage.
func (p *Pipeline) StageShell(s Stage) string {
	if s.Shell != "" {
		return s.Shell
	}
	if p.Shell != "" {
		return p.Shell
	}
	return defaultShell
}

// WorkdirOrDefault returns the configured workdir or the default.
func (p *Pipeline) WorkdirOrDefault() string {
	if p.Workdir != "" {
		return p.Workdir
	}
	return defaultWorkdir
}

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
