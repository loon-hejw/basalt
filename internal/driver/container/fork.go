package container

import (
	"context"
	"io"

	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/workspace"
)

func (b *Backend) pinFork(ids []string) (io.Closer, error) {
	store := image.NewStore(b.Store.Root)
	lock, err := store.LockLayers(true)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if err = store.BindRoot(b.Sessions.Manager.TaskFile(id)); err != nil {
			lock.Close()
			return nil, err
		}
	}
	return lock, nil
}

func (b *Backend) Fork(ctx context.Context, parent string, children []string) error {
	return b.Sessions.Fork(ctx, parent, children)
}
func (b *Backend) Merge(ctx context.Context, child string) (*workspace.Report, error) {
	return b.Sessions.Merge(ctx, child)
}
