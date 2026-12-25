package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/hejw/basalt/internal/core/storage"
)

func runDirectory(root, runID string) (string, error) {
	if !filepath.IsLocal(runID) || runID == "." || filepath.Base(runID) != runID {
		return "", fmt.Errorf("invalid pipeline run ID %q", runID)
	}
	return filepath.Join(root, "pipelines", runID), nil
}

func LoadRun(root, runID string) (*RunRecord, error) {
	dir, err := runDirectory(root, runID)
	if err != nil {
		return nil, err
	}
	var rec RunRecord
	if err := storage.ReadJSON(filepath.Join(dir, "run.json"), &rec); err != nil {
		return nil, fmt.Errorf("load run %q: %w", runID, err)
	}
	return &rec, nil
}

func ListRuns(root string) ([]*RunRecord, error) {
	entries, err := os.ReadDir(filepath.Join(root, "pipelines"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list runs: %w", err)
	}
	var out []*RunRecord
	for _, e := range entries {
		if e.IsDir() {
			if rec, err := LoadRun(root, e.Name()); err == nil {
				out = append(out, rec)
			}
		}
	}
	slices.SortFunc(out, func(a, b *RunRecord) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

func ReadStageLog(root, runID, logRel string) ([]byte, error) {
	dir, err := runDirectory(root, runID)
	if err != nil || logRel == "" {
		return nil, err
	}
	if !filepath.IsLocal(logRel) || filepath.Clean(logRel) == "." {
		return nil, fmt.Errorf("invalid stage log path %q", logRel)
	}
	data, err := os.ReadFile(filepath.Join(dir, logRel))
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read stage log: %w", err)
	}
	return data, nil
}
