package workspace

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/filetree"
	taskid "github.com/hejw/basalt/internal/core/id"
)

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

// Update merges from the session's own immutable base. Retrying after a lost
// CAS rereads HEAD and reevaluates the same draft, including path conflicts.
func Update(ctx context.Context, p Revisions, view View, req Change) (*Report, error) {
	var result *Report
	tmp, err := os.MkdirTemp("", "basalt-project-")
	if err != nil {
		return result, err
	}
	defer filetree.RemoveTree(tmp)
	dump, err := os.Create(filepath.Join(tmp, "draft.tar.gz"))
	if err != nil {
		return result, err
	}
	defer dump.Close()
	baseID, err := view.Export(ctx, dump)
	if err != nil {
		return result, err
	}
	if _, err = dump.Seek(0, 0); err != nil {
		return result, err
	}
	draft, err := unpackTree(dump, tmp)
	if err != nil {
		return result, err
	}
	base, err := revisionTree(ctx, p, baseID, tmp)
	if err != nil {
		return result, err
	}
	attempt := mergeAttempt{store: p, view: view, change: req, baseID: baseID, base: base, draft: draft}
	for {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		head, err := p.Head(ctx)
		if err != nil {
			return result, err
		}
		one, err := os.MkdirTemp(tmp, "merge-")
		if err != nil {
			return result, err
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
		latest, err = revisionTree(ctx, a.store, head.Revision, tmp)
		if err != nil {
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
	dir := filepath.Join(tmp, "merged")
	if err = os.Mkdir(dir, 0700); err != nil {
		return report, false, err
	}
	if err = materialize(dir, selected); err != nil {
		return report, false, err
	}
	archive, err := os.Create(filepath.Join(tmp, "merged.tar.gz"))
	if err != nil {
		return report, false, err
	}
	defer archive.Close()
	if err = filetree.PackLimited(archive, dir, FilesFormat, nil, filetree.DefaultArchiveBytes); err != nil {
		return report, false, err
	}
	if publish {
		id, err := taskid.New()
		if err != nil {
			return report, false, err
		}
		if _, err = archive.Seek(0, 0); err != nil {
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
			// An immutable bucket can disallow deletion. A losing candidate is
			// unreachable and must not block rebasing the session's draft.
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
