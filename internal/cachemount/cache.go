// Package cachemount manages node-local, project-scoped package manager caches.
package cachemount

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/storage"
	"golang.org/x/sys/unix"
)

const MaxEntryBytes int64 = 1 << 30

const Format = "basalt-dependencies-v1"

type Mount struct {
	Tool     string `json:"tool" yaml:"tool"`
	Mode     string `json:"mode" yaml:"mode"`
	Lockfile string `json:"lockfile" yaml:"lockfile"`
}

func (m Mount) Target() string { return "/cache/" + m.Tool }

func (m Mount) Variable() string {
	switch m.Tool {
	case "pip":
		return "PIP_CACHE_DIR"
	case "npm":
		return "npm_config_cache"
	case "gomod":
		return "GOMODCACHE"
	}
	return ""
}

// Parse accepts the CLI spelling TOOL:MODE:WORKSPACE_LOCKFILE.
func Parse(value string) (Mount, error) {
	parts := strings.SplitN(value, ":", 3)
	if len(parts) != 3 {
		return Mount{}, errors.New("expected tool:readonly|locked:lockfile")
	}
	m := Mount{Tool: parts[0], Mode: parts[1], Lockfile: parts[2]}
	return m, Validate("cli", []Mount{m})
}

func Validate(project string, mounts []Mount) error {
	if len(mounts) == 0 {
		return nil
	}
	if strings.TrimSpace(project) == "" || strings.ContainsRune(project, 0) {
		return errors.New("cache mounts require a project scope")
	}
	seen := map[string]bool{}
	for _, m := range mounts {
		if m.Variable() == "" || (m.Mode != "readonly" && m.Mode != "locked") || !fs.ValidPath(m.Lockfile) || m.Lockfile == "." || strings.ContainsRune(m.Lockfile, 0) {
			return errors.New("cache mount requires pip, npm or gomod, readonly or locked mode, and a workspace-relative lockfile")
		}
		if seen[m.Tool] {
			return fmt.Errorf("duplicate cache mount %s", m.Tool)
		}
		seen[m.Tool] = true
	}
	return nil
}

type Scope struct{ Tenant, Owner, Project, Runtime string }

type Lease struct {
	Mount
	Dir    string
	key    string
	digest string
	lock   *os.File
}

type Set struct {
	Entries    []Lease
	checkout   string
	digest     func(string) (string, error)
	EntryBytes int64
	hold       *storage.CacheHold
	detach     func() error
}

func FileDigest(ctx context.Context, workspace string, permitted func(string) bool) func(string) (string, error) {
	return func(path string) (string, error) {
		root, err := os.OpenRoot(workspace)
		if err != nil {
			return "", err
		}
		defer root.Close()
		f, err := safefs.OpenReadChecked(root, path, permitted)
		if err != nil {
			return "", err
		}
		defer f.Close()
		h := sha256.New()
		st, err := f.Stat()
		if err != nil {
			return "", err
		}
		if st.Size() > safefs.MaxFile {
			return "", errors.New("dependency lockfile exceeds 8 MiB")
		}
		r := io.LimitReader(f, safefs.MaxFile+1)
		var buf [32768]byte
		var size int
		for {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			n, err := r.Read(buf[:])
			size += n
			if size > safefs.MaxFile {
				return "", errors.New("dependency lockfile exceeds 8 MiB")
			}
			h.Write(buf[:n])
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return "", err
			}
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}
}

func lockKey(ctx context.Context, path string, mode int) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), mode|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
}

// Acquire stages private checkouts. The lock order is stable across independent processes.
func Acquire(ctx context.Context, base string, scope Scope, mounts []Mount, digest func(string) (string, error)) (*Set, error) {
	if err := Validate(scope.Project, mounts); err != nil {
		return nil, err
	}
	return acquire(ctx, base, scope, mounts, digest, false)
}

// AcquireMounted exposes only a filesystem with a kernel-enforced size limit to the command.
func AcquireMounted(ctx context.Context, base string, scope Scope, mounts []Mount, digest func(string) (string, error)) (*Set, error) {
	if err := Validate(scope.Project, mounts); err != nil {
		return nil, err
	}
	return acquire(ctx, base, scope, mounts, digest, true)
}

func acquire(ctx context.Context, base string, scope Scope, mounts []Mount, digest func(string) (string, error), mounted bool) (*Set, error) {
	s := &Set{digest: digest}
	if len(mounts) == 0 {
		return s, nil
	}
	plan, err := Plan(mounts)
	if err != nil {
		return nil, err
	}
	s.EntryBytes = plan.EntryBytes
	owner := fmt.Sprintf("%x", sha256.Sum256([]byte(scope.Tenant)))
	var names []string
	ordered := slices.Clone(mounts)
	slices.SortFunc(ordered, func(a, b Mount) int { return strings.Compare(a.Tool, b.Tool) })
	for _, m := range ordered {
		sum, err := digest(m.Lockfile)
		if err != nil {
			return nil, fmt.Errorf("cache lockfile %s: %w", m.Lockfile, err)
		}
		if raw, e := hex.DecodeString(sum); e != nil || len(raw) != sha256.Size {
			return nil, errors.New("invalid cache lockfile digest")
		}
		parts := []string{scope.Tenant, scope.Owner, scope.Project, runtime.GOOS, runtime.GOARCH, scope.Runtime, m.Tool, m.Lockfile, sum}
		name := fmt.Sprintf("%s-%x", owner, sha256.Sum256([]byte(strings.Join(parts, "\x00"))))
		names = append(names, name)
		s.Entries = append(s.Entries, Lease{Mount: m, digest: sum, key: filepath.Join(base, name)})
	}
	budget := storage.CacheBudget{Root: base, Node: plan.Node, Tenant: plan.Tenant, EntryLimit: plan.EntryBytes, Cleanup: recoverScratch}
	for {
		s.hold, err = budget.Reserve(owner, names, plan.ReserveBytes)
		if !errors.Is(err, storage.ErrCacheBusy) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
	if err != nil {
		return nil, err
	}
	hold := s.hold
	done := false
	defer func() {
		if !done {
			s.Close()
		}
	}()
	s.checkout = filepath.Join(hold.Dir, "tree")
	if err = os.Mkdir(s.checkout, 0700); err != nil {
		return nil, err
	}
	if mounted {
		s.detach, err = mountScratch(ctx, hold.Dir, s.checkout, plan)
		if err != nil {
			return nil, err
		}
	}
	for i := range s.Entries {
		entry := &s.Entries[i]
		entry.Dir = filepath.Join(s.checkout, entry.Tool)
		if err = os.MkdirAll(entry.key, 0700); err != nil {
			return nil, err
		}
		now := time.Now()
		if err = os.Chtimes(entry.key, now, now); err != nil {
			return nil, err
		}
		mode := unix.LOCK_SH
		if entry.Mode == "locked" {
			mode = unix.LOCK_EX
		}
		lock, err := lockKey(ctx, filepath.Join(entry.key, "lock"), mode)
		if err != nil {
			return nil, err
		}
		if entry.Mode == "locked" {
			entry.lock = lock
		}
		err = entry.restore(s.EntryBytes)
		if entry.Mode == "readonly" {
			err = errors.Join(err, lock.Close())
		}
		if err != nil {
			return nil, err
		}
	}
	done = true
	return s, nil
}

func (e Lease) restore(limit int64) error {
	if err := os.Mkdir(e.Dir, 0700); err != nil {
		return err
	}
	var head string
	err := storage.ReadJSON(filepath.Join(e.key, "head"), &head)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	raw, err := hex.DecodeString(head)
	if err != nil || len(raw) != sha256.Size {
		return errors.New("invalid cache generation")
	}
	obj, err := os.Open(filepath.Join(e.key, head+".tar.gz"))
	if err != nil {
		return err
	}
	st, err := obj.Stat()
	if err != nil {
		return errors.Join(err, obj.Close())
	}
	if st.Size() > limit {
		return obj.Close()
	}
	h := sha256.New()
	err = filetree.UnpackLimited(io.TeeReader(obj, h), e.Dir, Format, limit)
	if closeErr := obj.Close(); closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if errors.Is(err, filetree.ErrArchiveLimit) {
		if err := filetree.RemoveTree(e.Dir); err != nil {
			return err
		}
		return os.Mkdir(e.Dir, 0700)
	}
	if err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != head {
		return errors.New("cache generation digest mismatch")
	}
	return nil
}

func (s *Set) Close() error {
	var err error
	if s.detach != nil {
		err = s.detach()
	}
	for _, e := range s.Entries {
		if e.lock != nil {
			err = errors.Join(err, e.lock.Close())
		}
	}
	if s.hold != nil {
		if err == nil {
			err = s.hold.Close()
		} else {
			err = errors.Join(err, s.hold.ReleaseLock())
		}
	}
	return err
}

func (s *Set) CheckLockfiles() error {
	for _, entry := range s.Entries {
		if entry.Mode != "locked" {
			continue
		}
		sum, err := s.digest(entry.Lockfile)
		if err != nil {
			return err
		}
		if sum != entry.digest {
			return fmt.Errorf("dependency lockfile %s changed during execution", entry.Lockfile)
		}
	}
	return nil
}

// Publish prepares every locked generation while all writer leases are held.
// The previous heads and archives remain available until every switch is durable.
func (s *Set) Publish() (err error) {
	var batch []*cacheUpdate
	defer func() {
		for i := len(batch) - 1; i >= 0; i-- {
			u := batch[i]
			if err != nil && u.switched {
				if e := u.restoreHead(); e != nil {
					err = errors.Join(err, fmt.Errorf("restore cache head in %s: %w", u.stage, e))
					continue // retain both versions for recovery
				}
			}
			if err != nil && u.created {
				err = errors.Join(err, os.Remove(u.archive))
			}
			if e := os.RemoveAll(u.stage); e != nil {
				slog.Warn("remove cache publication staging", "path", u.stage, "error", e)
			}
		}
	}()
	if err = s.CheckLockfiles(); err != nil {
		return err
	}
	for _, entry := range s.Entries {
		if entry.Mode != "locked" {
			continue
		}
		stage, e := os.MkdirTemp(entry.key, ".publish-")
		if e != nil {
			return e
		}
		u := &cacheUpdate{key: entry.key, stage: stage}
		batch = append(batch, u)
		if err = u.prepare(entry.Dir, s.EntryBytes); err != nil {
			return err
		}
	}
	if err = s.CheckLockfiles(); err != nil {
		return err
	}
	for _, u := range batch {
		if err = os.Rename(filepath.Join(u.stage, "next"), filepath.Join(u.key, "head")); err != nil {
			return err
		}
		u.switched = true
		if err = syncCacheDir(u.key); err != nil {
			return err
		}
	}
	for _, u := range batch {
		if e := u.prune(); e != nil {
			slog.Warn("prune committed cache generations", "path", u.key, "error", e)
		}
	}
	return nil
}

type cacheUpdate struct {
	key, stage, archive         string
	previous, created, switched bool
}

func syncCacheDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (u *cacheUpdate) prepare(tree string, limit int64) error {
	err := os.Link(filepath.Join(u.key, "head"), filepath.Join(u.stage, "previous"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	u.previous = err == nil
	path := filepath.Join(u.stage, "archive")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	h := sha256.New()
	err = filetree.PackLimited(io.MultiWriter(f, h), tree, Format, nil, limit)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	u.archive = filepath.Join(u.key, sum+".tar.gz")
	if err = os.Link(path, u.archive); err == nil {
		u.created = true
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	if err = os.Remove(path); err != nil {
		return err
	}
	return storage.WriteJSON(filepath.Join(u.stage, "next"), sum, 0700, 0600)
}

func (u *cacheUpdate) restoreHead() error {
	head := filepath.Join(u.key, "head")
	var err error
	if u.previous {
		err = os.Rename(filepath.Join(u.stage, "previous"), head)
	} else {
		err = os.Remove(head)
	}
	if err != nil {
		return err
	}
	return syncCacheDir(u.key)
}

func (u *cacheUpdate) prune() error {
	files, err := os.ReadDir(u.key)
	if err != nil {
		return err
	}
	for _, f := range files {
		name := f.Name()
		if f.IsDir() && name != filepath.Base(u.stage) && strings.HasPrefix(name, ".publish-") {
			if err := filetree.RemoveTree(filepath.Join(u.key, name)); err != nil {
				return err
			}
			continue
		}
		if name != filepath.Base(u.archive) && (strings.HasSuffix(name, ".tar.gz") || strings.HasPrefix(name, ".generation-")) {
			if err := os.Remove(filepath.Join(u.key, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// DiskPlan covers both the on-disk heads and the peak temporary space needed
// for a checkout and publication. ImageBytes includes ext4 formatting costs.
type DiskPlan struct{ EntryBytes, DataBytes, ImageBytes, ReserveBytes, Inodes, Node, Tenant int64 }

func Plan(mounts []Mount) (DiskPlan, error) {
	var p DiskPlan
	n := int64(len(mounts))
	if n == 0 {
		return p, errors.New("cache plan requires mounts")
	}
	entry, err := storage.ByteLimit("BASALT_CACHE_ENTRY_BYTES", MaxEntryBytes)
	if err != nil {
		return p, err
	}
	p.Node, err = storage.ByteLimit("BASALT_CACHE_NODE_BYTES", 16<<30)
	if err != nil {
		return p, err
	}
	p.Tenant, err = storage.ByteLimit("BASALT_CACHE_TENANT_BYTES", 4<<30)
	if err != nil {
		return p, err
	}
	var writers int64
	for _, m := range mounts {
		if m.Mode == "locked" {
			writers++
		}
	}
	format := (128 + n*32) << 20
	metadata := (n + 1) * 65536
	room := min(p.Node, p.Tenant) - format - 2*metadata
	p.EntryBytes = min(entry, MaxEntryBytes, room/(2*n+writers))
	if p.EntryBytes < 1 {
		return p, errors.New("insufficient cache checkout budget")
	}
	p.DataBytes = n * p.EntryBytes
	p.ImageBytes = (p.DataBytes + format) &^ 4095
	p.ReserveBytes = p.ImageBytes + writers*p.EntryBytes + metadata
	p.Inodes = n*filetree.MaxArchiveEntries + 32
	return p, nil
}
