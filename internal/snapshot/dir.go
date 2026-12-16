package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

type directoryStore string

func (d directoryStore) Under(rel string) (Backend, error) {
	if !validNamespace(rel) {
		return nil, errors.New("invalid storage namespace")
	}
	if _, err := os.Stat(string(d)); err != nil {
		return nil, err
	}
	dir := filepath.Join(string(d), rel)
	return directoryStore(dir), os.MkdirAll(dir, 0700)
}

func (d directoryStore) CheckConditions(context.Context) error { return nil }

func (d directoryStore) Upload(ctx context.Context, id string, f *os.File) error {
	name, err := archiveName(id)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(string(d), ".snapshot-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = io.Copy(tmp, f); err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), filepath.Join(string(d), name)); err != nil {
		return err
	}
	parent, err := os.Open(string(d))
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func (d directoryStore) Download(ctx context.Context, id string) (io.ReadCloser, error) {
	name, err := archiveName(id)
	if err != nil {
		return nil, err
	}
	return os.Open(filepath.Join(string(d), name))
}

func (d directoryStore) DiscardRevision(ctx context.Context, id string) error {
	name, err := archiveName(id)
	if err != nil {
		return err
	}
	return os.Remove(filepath.Join(string(d), name))
}

func (d directoryStore) Head(ctx context.Context) (workspace.Head, error) {
	data, err := os.ReadFile(filepath.Join(string(d), "HEAD"))
	if errors.Is(err, os.ErrNotExist) {
		return workspace.Head{}, nil
	}
	if err != nil {
		return workspace.Head{}, err
	}
	return parseHead(data, "")
}

func (d directoryStore) Advance(ctx context.Context, before workspace.Head, revision string) (bool, error) {
	if !taskid.Valid(revision) {
		return false, errors.New("invalid workspace revision")
	}
	lock, err := os.OpenFile(filepath.Join(string(d), "HEAD.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return false, fmt.Errorf("lock workspace HEAD: %w", err)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-tick.C:
		}
	}
	current, err := d.Head(ctx)
	if err != nil || current.Revision != before.Revision {
		return false, err
	}
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return false, err
	}
	defer root.Close()
	err = safefs.WriteFile(root, "HEAD", []byte(revision))
	return err == nil, err
}
