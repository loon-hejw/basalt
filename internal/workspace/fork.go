package workspace

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/filetree"
)

// Directory is a private session workspace without a published revision.
type Directory string

func (d Directory) Export(_ context.Context, out *os.File) (string, error) {
	return "", filetree.PackLimited(out, string(d), FilesFormat, Private, filetree.DefaultArchiveBytes)
}

func (d Directory) Install(_ context.Context, in *os.File, _ string) error {
	tmp, err := os.MkdirTemp(filepath.Dir(string(d)), ".merge-")
	if err != nil {
		return err
	}
	defer filetree.RemoveTree(tmp)
	if err = Stage(in, string(d), tmp); err != nil {
		return err
	}
	return filetree.ExchangeDirs(tmp, string(d))
}

// MergeFork applies the child's changes since the immutable fork point to the
// parent's current draft. It consumes and closes forkPoint after indexing the baseline.
func MergeFork(ctx context.Context, forkPoint io.ReadCloser, child, parent View) (*Report, error) {
	tmp, err := os.MkdirTemp("", "basalt-fork-merge-")
	if err != nil {
		return nil, errors.Join(err, forkPoint.Close())
	}
	defer filetree.RemoveTree(tmp)
	base, err := unpackTree(forkPoint, tmp)
	if err = errors.Join(err, forkPoint.Close()); err != nil {
		return nil, err
	}
	if err = filetree.RemoveTree(base.dir); err != nil {
		return nil, err
	}
	read := func(view View) (tree, string, error) {
		f, err := os.CreateTemp(tmp, "draft-*.tar.gz")
		if err != nil {
			return tree{}, "", err
		}
		defer os.Remove(f.Name())
		defer f.Close()
		rev, err := view.Export(ctx, f)
		if err != nil {
			return tree{}, "", err
		}
		if _, err = f.Seek(0, 0); err != nil {
			return tree{}, "", err
		}
		t, err := unpackTree(f, tmp)
		return t, rev, err
	}
	draft, _, err := read(child)
	if err != nil {
		return nil, err
	}
	current, rev, err := read(parent)
	if err != nil {
		return nil, err
	}
	selected, conflicts := merge(base, draft, current, nil, false)
	if len(conflicts) != 0 {
		return &Report{Status: "conflict", Conflicts: conflicts}, nil
	}
	if !sameView(selected, current) {
		dir := filepath.Join(tmp, "merged")
		if err = os.Mkdir(dir, 0700); err != nil {
			return nil, err
		}
		if err = materialize(dir, selected); err != nil {
			return nil, err
		}
		out, err := os.CreateTemp(tmp, "merged-*.tar.gz")
		if err != nil {
			return nil, err
		}
		defer out.Close()
		if err = filetree.PackLimited(out, dir, FilesFormat, nil, filetree.DefaultArchiveBytes); err != nil {
			return nil, err
		}
		if _, err = out.Seek(0, 0); err != nil {
			return nil, err
		}
		if err = parent.Install(ctx, out, rev); err != nil {
			return nil, err
		}
	}
	return &Report{Status: "merged", Revision: rev}, nil
}

var ErrNotFork = errors.New("sandbox has no fork parent")
