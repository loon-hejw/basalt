package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"golang.org/x/sys/unix"
)

var (
	ErrCacheCapacity = errors.New("node or tenant cache budget exhausted")
	ErrCacheBusy     = errors.New("cache capacity reserved by another operation")
)

type CacheBudget struct {
	Root                     string
	Node, Tenant, EntryLimit int64
	Idle                     time.Duration
	Cleanup                  func(string) error
}
type reservation struct {
	Tenant string
	Keys   []string
	Bytes  int64
}
type CacheHold struct {
	Dir  string
	lock *os.File
}

func ByteLimit(env string, fallback int64) (int64, error) {
	v := os.Getenv(env)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 || n > 1<<50 {
		return 0, fmt.Errorf("invalid byte limit %s", env)
	}
	return n, nil
}

func (h *CacheHold) ReleaseLock() error { return h.lock.Close() }

func (h *CacheHold) Close() error {
	guard, err := Lock(filepath.Join(filepath.Dir(h.Dir), ".budget"), false, 0700)
	if err != nil {
		return errors.Join(err, h.lock.Close())
	}
	defer guard.Close()
	return errors.Join(filetree.RemoveTree(h.Dir), h.lock.Close())
}

func (b CacheBudget) Sweep() error {
	guard, err := Lock(filepath.Join(b.Root, ".budget"), false, 0700)
	if err != nil {
		return err
	}
	defer guard.Close()
	return b.collect("", nil, 0)
}

func (b CacheBudget) Reserve(tenant string, keys []string, n int64) (*CacheHold, error) {
	guard, err := Lock(filepath.Join(b.Root, ".budget"), false, 0700)
	if err != nil {
		return nil, err
	}
	defer guard.Close()
	if err = b.collect(tenant, keys, n); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(b.Root, ".hold-")
	if err != nil {
		return nil, err
	}
	lock, err := Lock(filepath.Join(dir, "lock"), false, 0700)
	if err != nil {
		return nil, errors.Join(err, filetree.RemoveTree(dir))
	}
	if err = WriteJSON(filepath.Join(dir, "reservation"), reservation{tenant, keys, n}, 0700, 0600); err != nil {
		return nil, errors.Join(err, filetree.RemoveTree(dir), lock.Close())
	}
	return &CacheHold{dir, lock}, nil
}

type cacheItem struct {
	name, tenant string
	size         int64
	used         time.Time
}

func (b CacheBudget) collect(tenant string, keys []string, request int64) error {
	entries, err := os.ReadDir(b.Root)
	if err != nil {
		return err
	}
	active, held := map[string]bool{}, map[string]bool{}
	for _, k := range keys {
		active[k] = true
	}
	var releasableNode, releasableTenant int64
	nodeBytes, tenantBytes := request, request
	addBytes := func(itemTenant string, delta int64, n, tn *int64) {
		*n += delta
		if itemTenant == tenant {
			*tn += delta
		}
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".hold-") {
			continue
		}
		dir := filepath.Join(b.Root, e.Name())
		lock, err := os.Open(filepath.Join(dir, "lock"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			if b.Cleanup != nil {
				err = b.Cleanup(dir)
			}
			if err == nil {
				err = filetree.RemoveTree(dir)
			}
			lock.Close()
			if err != nil {
				return err
			}
			continue
		}
		lock.Close()
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		var r reservation
		if err = ReadJSON(filepath.Join(dir, "reservation"), &r); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		addBytes(r.Tenant, r.Bytes, &nodeBytes, &tenantBytes)
		addBytes(r.Tenant, r.Bytes, &releasableNode, &releasableTenant)
		for _, k := range r.Keys {
			held[k], active[k] = true, true
		}
	}
	var idle []cacheItem
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		owner, _, _ := strings.Cut(e.Name(), "-")
		item := cacheItem{name: e.Name(), tenant: owner, used: info.ModTime()}
		err = filepath.WalkDir(filepath.Join(b.Root, e.Name()), func(_ string, d fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			st, err := d.Info()
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			item.size += max(4096, st.Sys().(*syscall.Stat_t).Blocks*512)
			return nil
		})
		if err != nil {
			return err
		}
		addBytes(item.tenant, item.size, &nodeBytes, &tenantBytes)
		ours := slices.Contains(keys, item.name)
		exceedsEntry := b.EntryLimit > 0 && item.size > b.EntryLimit+65536
		if held[item.name] && (!ours || exceedsEntry) {
			addBytes(item.tenant, item.size, &releasableNode, &releasableTenant)
		}
		if (!active[item.name] || (ours && !held[item.name] && exceedsEntry)) && !strings.HasPrefix(item.name, "checkout-") {
			idle = append(idle, item)
		}
	}
	slices.SortFunc(idle, func(a, c cacheItem) int { return a.used.Compare(c.used) })
	for _, i := range idle {
		expired := b.Idle > 0 && time.Since(i.used) > b.Idle
		if !expired && nodeBytes <= b.Node && (i.tenant != tenant || tenantBytes <= b.Tenant) {
			continue
		}
		path := filepath.Join(b.Root, i.name)
		lock, err := os.Open(filepath.Join(path, "lock"))
		if err == nil {
			if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
				lock.Close()
				continue
			} else if err != nil {
				lock.Close()
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		err = filetree.RemoveTree(path)
		if lock != nil {
			lock.Close()
		}
		if err != nil {
			return err
		}
		addBytes(i.tenant, -i.size, &nodeBytes, &tenantBytes)
	}
	if nodeBytes > b.Node || tenantBytes > b.Tenant {
		if nodeBytes-releasableNode <= b.Node && tenantBytes-releasableTenant <= b.Tenant {
			return ErrCacheBusy
		}
		return ErrCacheCapacity
	}
	return nil
}
