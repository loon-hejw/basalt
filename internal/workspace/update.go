package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/filetree"
	taskid "github.com/hejw/basalt/internal/core/id"
)

var ErrNotFork = errors.New("sandbox has no fork parent")

func unpackTree(r io.Reader, tmp string) (tree, error) {
	dir, err := os.MkdirTemp(tmp, "tree-")
	if err != nil {
		return tree{}, err
	}
	if r != nil {
		if err = filetree.UnpackLimited(r, dir, FilesFormat, filetree.DefaultArchiveBytes); err != nil {
			return tree{}, err
		}
	}
	return inspect(dir)
}

func exportViewToTree(ctx context.Context, view View, tmp string) (tree, string, error) {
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

func packMerged(tmp string, selected map[string]choice) (*os.File, error) {
	dir := filepath.Join(tmp, "merged")
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, err
	}
	if err := materialize(dir, selected); err != nil {
		return nil, err
	}
	archive, err := os.CreateTemp(tmp, "merged-*.tar.gz")
	if err != nil {
		return nil, err
	}
	if err = filetree.PackLimited(archive, dir, FilesFormat, nil, filetree.DefaultArchiveBytes); err != nil {
		archive.Close()
		return nil, err
	}
	if _, err = archive.Seek(0, 0); err != nil {
		archive.Close()
		return nil, err
	}
	return archive, nil
}

func revisionTree(ctx context.Context, p Revisions, id, tmp string) (tree, error) {
	if id == "" {
		return unpackTree(nil, tmp)
	}
	r, err := p.Download(ctx, id)
	if err != nil {
		return tree{}, err
	}
	defer r.Close()
	t, err := unpackTree(r, tmp)
	if err != nil {
		return tree{}, fmt.Errorf("read workspace revision %s: %w", id, err)
	}
	return t, nil
}

func Update(ctx context.Context, p Revisions, view View, req Change) (*Report, error) {
	tmp, err := os.MkdirTemp("", "basalt-project-")
	if err != nil {
		return nil, err
	}
	defer filetree.RemoveTree(tmp)
	draft, baseID, err := exportViewToTree(ctx, view, tmp)
	if err != nil {
		return nil, err
	}
	base, err := revisionTree(ctx, p, baseID, tmp)
	if err != nil {
		return nil, err
	}
	attempt := mergeAttempt{p, view, req, baseID, base, draft}
	for {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		head, err := p.Head(ctx)
		if err != nil {
			return nil, err
		}
		one, err := os.MkdirTemp(tmp, "merge-")
		if err != nil {
			return nil, err
		}
		out, retry, err := attempt.updateAtHead(ctx, head, one)
		filetree.RemoveTree(one)
		if !retry || err != nil {
			return out, err
		}
	}
}

type mergeAttempt struct {
	store       Revisions
	view        View
	change      Change
	baseID      string
	base, draft tree
}

func (a mergeAttempt) updateAtHead(ctx context.Context, head Head, tmp string) (*Report, bool, error) {
	report := &Report{Base: a.baseID, Revision: head.Revision}
	if len(a.change.Resolve) > 0 && a.change.Revision != head.Revision {
		report.Status = "stale_revision"
		return report, false, nil
	}
	latest := a.base
	var err error
	if head.Revision != a.baseID {
		if latest, err = revisionTree(ctx, a.store, head.Revision, tmp); err != nil {
			return report, false, err
		}
	}
	saving := a.change.Save
	selected, conflicts := merge(a.base, a.draft, latest, a.change.Resolve, saving)
	if len(conflicts) > 0 {
		report.Status, report.Conflicts = "conflict", conflicts
		return report, false, nil
	}
	report.Status = "synced"
	publish := saving && !sameView(selected, latest)
	if saving {
		report.Status = "saved"
	}
	if !publish && sameView(selected, a.draft) && a.baseID == head.Revision && a.baseID != "" {
		return report, false, nil
	}
	archive, err := packMerged(tmp, selected)
	if err != nil {
		return report, false, err
	}
	defer archive.Close()
	if publish {
		id, err := taskid.New()
		if err != nil {
			return report, false, err
		}
		if err = a.store.Upload(ctx, id, archive); err != nil {
			return report, false, err
		}
		won, err := a.store.Advance(ctx, head, id)
		if err != nil {
			return report, false, err
		}
		if !won {
			if cleanupErr := a.store.DiscardRevision(ctx, id); cleanupErr != nil {
				log.Printf("retain unpublished workspace revision %s: %v", id, cleanupErr)
			}
			return report, true, nil
		}
		report.Revision = id
	}
	if _, err = archive.Seek(0, 0); err == nil {
		err = a.view.Install(ctx, archive, report.Revision)
	}
	if err != nil {
		if publish {
			return report, false, fmt.Errorf("workspace revision %s was published, local checkout failed; sync the preserved draft: %w", report.Revision, err)
		}
		return report, false, err
	}
	return report, false, nil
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
	draft, _, err := exportViewToTree(ctx, child, tmp)
	if err != nil {
		return nil, err
	}
	current, rev, err := exportViewToTree(ctx, parent, tmp)
	if err != nil {
		return nil, err
	}
	selected, conflicts := merge(base, draft, current, nil, false)
	if len(conflicts) != 0 {
		return &Report{Status: "conflict", Conflicts: conflicts}, nil
	}
	if !sameView(selected, current) {
		out, err := packMerged(tmp, selected)
		if err != nil {
			return nil, err
		}
		defer out.Close()
		if err = parent.Install(ctx, out, rev); err != nil {
			return nil, err
		}
	}
	return &Report{Status: "merged", Revision: rev}, nil
}
