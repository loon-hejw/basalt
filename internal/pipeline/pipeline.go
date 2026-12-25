// Package pipeline parses and executes a simple CI pipeline: ordered stages,
// each run in a container, sharing a workspace directory.
package pipeline

import (
	"cmp"
	"fmt"
	"path/filepath"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/safefs"
	"gopkg.in/yaml.v3"
)

type Pipeline struct {
	CacheProject string  `yaml:"cache_project"`
	Policy       string  `yaml:"policy"`
	Image        string  `yaml:"image"`
	Workdir      string  `yaml:"workdir"`
	Shell        string  `yaml:"shell"`
	Context      string  `yaml:"context"`
	Stages       []Stage `yaml:"stages"`
}

type Stage struct {
	CacheMounts []cachemount.Mount `yaml:"cache_mounts"`
	Name        string             `yaml:"name"`
	Image       string             `yaml:"image"`
	Shell       string             `yaml:"shell"`
	Env         map[string]string  `yaml:"env"`
	Steps       []string           `yaml:"steps"`
}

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

func (p *Pipeline) StageImage(s Stage) string { return cmp.Or(s.Image, p.Image) }
func (p *Pipeline) StageShell(s Stage) string { return cmp.Or(s.Shell, p.Shell, "/bin/sh") }
func (p *Pipeline) WorkdirOrDefault() string  { return cmp.Or(p.Workdir, "/workspace") }

// ResolveContext picks the effective context dir (flag wins over yaml), resolved against yamlDir if relative.
func ResolveContext(yamlDir, flagCtx, yamlCtx string) string {
	ctx := cmp.Or(flagCtx, yamlCtx)
	if ctx == "" {
		return ""
	}
	if filepath.IsAbs(ctx) {
		return filepath.Clean(ctx)
	}
	return filepath.Join(yamlDir, ctx)
}
