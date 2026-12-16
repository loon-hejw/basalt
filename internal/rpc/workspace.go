package rpc

import (
	"context"

	"github.com/hejw/basalt/internal/workspace"
)

func UpdateWorkspace(ctx context.Context, store workspace.Revisions, view workspace.View, r Request) (Result, error) {
	if !r.IsWorkspace() {
		return Result{}, ErrUnknownTool
	}
	if err := r.ValidateTool(); err != nil {
		return Result{}, err
	}
	report, err := workspace.Update(ctx, store, view, workspace.Change{Save: r.Op == WorkspaceSave, Revision: r.Revision, Resolve: r.Resolve})
	return Result{Workspace: report}, err
}
