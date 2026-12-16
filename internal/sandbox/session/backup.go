//go:build darwin || linux

package session

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hejw/basalt/internal/core/filetree"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/snapshot"
	"github.com/hejw/basalt/internal/workspace"
)

func (m *Manager) backup(t Task) (snapshot.Backend, string, string, error) {
	p, err := m.profile(t.Storage)
	identity := t.ID + "/" + t.Runtime
	if p := t.SecurityPolicy(); p != nil {
		identity += "/" + p.Digest()
	}
	dir := filepath.Join(m.dataPath(t.ID), "workspace")
	if err == nil && t.Workspace != nil {
		p, err = snapshot.ForWorkspace(p, *t.Workspace)
		if err == nil {
			p, err = p.Under("sessions")
		}
		dir = string(m.slot(t.ID))
		identity += "/" + t.Workspace.Key()
	}
	if t.Workload != nil && t.Workload.Spec.WritableRoot {
		dir = m.dataPath(t.ID)
		identity += "/private-oci-v1/" + filepath.Base(t.Workload.ImageRoot)
	}
	if t.Workload != nil && t.Workload.Spec.RequiresDiskQuota() {
		identity += "/disk-" + strconv.Itoa(t.Workload.Spec.DiskGiB)
	}
	return p, dir, identity, err
}

// DiscardSnapshot retires only this session archive in its tenant/project namespace.
func (m *Manager) DiscardSnapshot(ctx context.Context, id, profile string, ref *workspace.Ref, fork bool) error {
	if profile == "local" {
		return nil
	}
	p, _, _, err := m.backup(Task{ID: id, Storage: profile, Workspace: ref})
	if err != nil {
		return err
	}
	if fork {
		bases, err := p.Under("fork-bases")
		if err != nil {
			return err
		}
		if err = bases.DiscardRevision(ctx, id); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	err = p.DiscardRevision(ctx, id)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (m *Manager) push(ctx context.Context, t Task) error {
	if t.Storage == "local" {
		return nil
	}
	p, source, identity, err := m.backup(t)
	if err != nil {
		return err
	}
	dir := m.path(t.ID)
	if t.ForkParent != "" {
		bases, err := p.Under("fork-bases")
		if err != nil {
			return err
		}
		point, err := os.Open(filepath.Join(dir, "fork-base.tar.gz"))
		if err != nil {
			return err
		}
		err = errors.Join(bases.Upload(ctx, t.ID, point), point.Close())
		if err != nil {
			return err
		}
	}
	f, err := os.CreateTemp(dir, ".upload-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	comment := ""
	if t.ForkParent != "" {
		comment = "fork-parent=" + t.ForkParent
	}
	pack := filetree.PackWithComment
	if t.Workload != nil && t.Workload.Spec.WritableRoot {
		pack = filetree.PackPrivate
	}
	if err = pack(f, source, identity, comment); err != nil {
		return err
	}
	if _, err = f.Seek(0, 0); err != nil {
		return err
	}
	return p.Upload(ctx, t.ID, f)
}

func (m *Manager) pull(ctx context.Context, t *Task) error {
	if t.Storage == "local" {
		return nil
	}
	p, dest, identity, err := m.backup(*t)
	if err != nil {
		return err
	}
	r, err := p.Download(ctx, t.ID)
	if err != nil {
		return err
	}
	defer r.Close()
	dir := m.path(t.ID)
	parentDir := m.dataPath(t.ID)
	private := t.Workload != nil && t.Workload.Spec.WritableRoot
	if private {
		parentDir = filepath.Dir(parentDir)
	}
	pending, err := os.MkdirTemp(parentDir, ".restore-")
	if err != nil {
		return err
	}
	defer filetree.RemoveTree(pending)
	unpack := filetree.UnpackWithComment
	if private {
		unpack = filetree.UnpackPrivate
	}
	comment, err := unpack(r, pending, identity)
	if err != nil {
		return err
	}
	if t.Workspace != nil {
		slot := pending
		if private {
			slot = filepath.Join(pending, "view")
		}
		if _, err = workspace.Slot(slot).Base(); err != nil {
			return err
		}
	}
	parent := ""
	if comment != "" {
		var ok bool
		parent, ok = strings.CutPrefix(comment, "fork-parent=")
		if !ok || !taskid.Valid(parent) || parent == t.ID {
			return errors.New("invalid fork parent in snapshot")
		}
	}
	if t.ForkParent != "" && t.ForkParent != parent {
		return errors.New("snapshot fork parent differs from its assignment")
	}
	if parent != "" {
		bases, err := p.Under("fork-bases")
		if err != nil {
			return err
		}
		src, err := bases.Download(ctx, t.ID)
		if err != nil {
			return err
		}
		defer src.Close()
		point, err := os.CreateTemp(dir, ".restore-fork-")
		if err != nil {
			return err
		}
		defer os.Remove(point.Name())
		_, err = io.Copy(point, src)
		if err = errors.Join(err, point.Close()); err != nil {
			return err
		}
		if err = os.Rename(point.Name(), filepath.Join(dir, "fork-base.tar.gz")); err != nil {
			return err
		}
	}
	if err = filetree.ExchangeDirs(pending, dest); err != nil {
		return err
	}
	t.ForkParent = parent
	if t.Workload != nil {
		t.Workload.Spec.ForkParent = parent
	}
	return nil
}
