package microvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/rpc"
)

// A node owns the generations. The guest sees only a per-execution checkout.
func (s *supervisor) withCaches(ctx context.Context, run func(context.Context) (rpc.Result, error)) (result rpc.Result, err error) {
	spec := s.task.Spec
	if spec == nil || len(spec.CacheMounts) == 0 {
		return run(ctx)
	}
	// Both cached entry points hold the machine mutation lock through cleanup.
	if err := s.machine.deleteGuestCaches(ctx, s.machine.pendingDeletes); err != nil {
		return result, fmt.Errorf("clean previous guest cache checkout: %w", err)
	}
	guest := s.machine.guest
	digest := func(path string) (string, error) {
		r, err := guest.Call(ctx, rpc.Request{Op: rpc.OpCacheDigest, Path: path})
		if err != nil {
			return "", err
		}
		return string(r.Data), nil
	}
	scope := spec.CacheScope(s.task.TemplateVersion + "/" + s.task.ImageKey)
	if !s.task.ClusterManaged && scope.Owner == "" {
		scope.Tenant = "local"
		scope.Owner = fmt.Sprintf("uid-%d", s.uid)
	}
	cache, err := cachemount.AcquireMounted(ctx, s.config.CacheRoot, scope, spec.CacheMounts, digest)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, cache.Close()) }()
	key, err := id.New()
	if err != nil {
		return result, err
	}
	s.machine.cacheSeq++
	limit := min(int64(s.task.Disk)<<30, cache.EntryBytes)
	var mounts []rpc.GuestCache
	defer func() {
		// A lost cleanup reply must not change the outcome of a completed command.
		if e := s.machine.deleteGuestCaches(context.WithoutCancel(ctx), mounts); e != nil {
			slog.Warn("guest cache cleanup pending", "task", s.task.ID, "error", e)
		}
	}()
	for _, e := range cache.Entries {
		m := rpc.GuestCache{Lease: key, Tool: e.Tool, ReadOnly: e.Mode == "readonly", Seq: s.machine.cacheSeq}
		mounts = append(mounts, m)
		if err = uploadCache(ctx, guest, m, e.Dir, limit); err != nil {
			return result, err
		}
	}
	result, err = run(rpc.WithGuestCaches(ctx, mounts))
	if err != nil || result.ExitCode != 0 || result.TimedOut {
		return result, err
	}
	if err = cache.CheckLockfiles(); err != nil {
		return result, err
	}
	for i, e := range cache.Entries {
		if e.Mode != "locked" {
			continue
		}
		if err = downloadCache(ctx, guest, mounts[i], e.Dir, limit); err != nil {
			return result, err
		}
	}
	return result, cache.Publish()
}

// Failed leases stay on the machine until DELETE succeeds or the VM exits.
func (m *machine) deleteGuestCaches(ctx context.Context, mounts []rpc.GuestCache) error {
	if len(mounts) == 0 {
		return nil
	}
	clean, cancel := context.WithTimeout(ctx, toolDrainTimeout+10*time.Second)
	defer cancel()
	go func() {
		select {
		case <-m.done:
			cancel()
		case <-clean.Done():
		}
	}()

	errs := make([]error, len(mounts))
	var wg sync.WaitGroup
	for i, mount := range mounts {
		wg.Go(func() {
			body, err := m.guest.CacheTransfer(clean, http.MethodDelete, mount, 0, nil)
			if err == nil {
				err = body.Close()
			}
			if err != nil {
				errs[i] = fmt.Errorf("delete %s/%s: %w", mount.Lease, mount.Tool, err)
			}
		})
	}
	wg.Wait()
	m.pendingDeletes = nil
	for i, err := range errs {
		if err != nil {
			m.pendingDeletes = append(m.pendingDeletes, mounts[i])
		}
	}
	return errors.Join(errs...)
}

func uploadCache(ctx context.Context, c *rpc.Client, m rpc.GuestCache, dir string, limit int64) error {
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := filetree.PackLimited(w, dir, cachemount.Format, nil, limit)
		w.CloseWithError(err)
		done <- err
	}()
	res, err := c.CacheTransfer(ctx, http.MethodPut, m, limit, r)
	r.CloseWithError(err)
	if res != nil {
		err = errors.Join(err, res.Close())
	}
	return errors.Join(err, <-done)
}

func downloadCache(ctx context.Context, c *rpc.Client, m rpc.GuestCache, dir string, limit int64) error {
	res, err := c.CacheTransfer(ctx, http.MethodGet, m, limit, nil)
	if err != nil {
		return err
	}
	defer res.Close()
	// The checkout is private to this command. The immutable head is only
	// replaced by Publish after all returned files and the lockfile validate.
	if err := filetree.RemoveTree(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	return filetree.UnpackLimited(res, dir, cachemount.Format, limit)
}

func (s *supervisor) runCacheStage(ctx context.Context, c rpc.StageCommand, out, stderr io.Writer) (int, error) {
	r, err := s.withCaches(ctx, func(ctx context.Context) (rpc.Result, error) {
		code, e := s.machine.guest.Stage().Run(ctx, c, "", out, stderr)
		return rpc.Result{ExitCode: code}, e
	})
	return r.ExitCode, err
}
