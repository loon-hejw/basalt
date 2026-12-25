package cachemount

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestGenerationsScopeAndWriterLock(t *testing.T) {
	base, ws := t.TempDir(), t.TempDir()
	write := func(path, value string) { t.Helper(); must(t, os.WriteFile(path, []byte(value), 0600)) }
	lockfile := filepath.Join(ws, "requirements.txt")
	write(lockfile, "first")
	scope := Scope{"red", "alice", "sample", "python3"}
	mount := Mount{"pip", "locked", "requirements.txt"}
	acquire := func(ctx context.Context, sc Scope, m Mount) (*Set, error) {
		return Acquire(ctx, base, sc, []Mount{m}, FileDigest(t.Context(), ws, nil))
	}
	open := func(sc Scope, m Mount) *Set { t.Helper(); s, err := acquire(t.Context(), sc, m); must(t, err); return s }
	read := func(s *Set) (string, error) { b, e := os.ReadFile(filepath.Join(s.Entries[0].Dir, "wheel")); return string(b), e }

	s := open(scope, mount)
	write(filepath.Join(s.Entries[0].Dir, "wheel"), "old")
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Millisecond)
	defer cancel()
	if _, err := acquire(ctx, scope, mount); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	must(t, s.Publish())
	must(t, s.Close())

	s = open(scope, mount)
	write(filepath.Join(s.Entries[0].Dir, "wheel"), "aborted")
	write(lockfile, "changed")
	if s.Publish() == nil {
		t.Fatal("cache published with a different lockfile")
	}
	write(lockfile, "first")
	must(t, s.Close())

	mount.Mode = "readonly"
	s = open(scope, mount)
	if v, err := read(s); err != nil || v != "old" {
		t.Fatal(v, err)
	}
	s.Close()
	for _, sc := range []Scope{{"red", "bob", "sample", "python3"}, {"blue", "alice", "sample", "python3"}, {"red", "alice", "other", "python3"}, {"red", "alice", "sample", "python4"}} {
		s = open(sc, mount)
		if _, err := read(s); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("scope reused %v: %v", sc, err)
		}
		s.Close()
	}
	write(lockfile, "second")
	s = open(scope, mount)
	defer s.Close()
	if _, err := read(s); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestOverwrittenGenerationAndCleanup(t *testing.T) {
	base, ws := t.TempDir(), t.TempDir()
	must(t, os.WriteFile(filepath.Join(ws, "go.sum"), []byte("lock"), 0600))
	for _, value := range []string{"a", "b"} {
		s, err := Acquire(t.Context(), base, Scope{Project: "p"}, []Mount{{"gomod", "locked", "go.sum"}}, FileDigest(t.Context(), ws, nil))
		must(t, err)
		e := s.Entries[0]
		must(t, os.WriteFile(filepath.Join(e.Dir, "module"), []byte(value), 0600))
		must(t, s.Publish())
		must(t, s.Close())
		if gens, err := filepath.Glob(filepath.Join(e.key, "*.tar.gz")); err != nil || len(gens) != 1 {
			t.Fatal(gens, err)
		}
		if _, err = os.Stat(e.Dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

func TestFailedBatchKeepsBothHeads(t *testing.T) {
	for _, failure := range []string{"pack", "switch"} {
		t.Run(failure, func(t *testing.T) {
			s := &Set{EntryBytes: 1 << 20, digest: func(string) (string, error) { return "lock", nil }}
			for _, tool := range []string{"npm", "pip"} {
				s.Entries = append(s.Entries, Lease{Mount: Mount{tool, "locked", tool}, key: t.TempDir(), Dir: t.TempDir(), digest: "lock"})
			}
			must(t, s.Publish())
			var heads []string
			for _, e := range s.Entries {
				b, err := os.ReadFile(filepath.Join(e.key, "head"))
				must(t, err)
				heads = append(heads, string(b))
				must(t, os.WriteFile(filepath.Join(e.Dir, "package"), []byte("changed"), 0600))
			}
			second := s.Entries[1]
			if failure == "pack" {
				must(t, os.Truncate(filepath.Join(second.Dir, "package"), s.EntryBytes+1))
			} else {
				s.digest = func(name string) (string, error) {
					if name == second.Lockfile {
						if files, err := filepath.Glob(filepath.Join(second.key, ".publish-*", "next")); err != nil {
							return "", err
						} else if len(files) == 1 {
							return "lock", os.Remove(files[0])
						}
					}
					return "lock", nil
				}
			}
			if s.Publish() == nil {
				t.Fatal("expected publication error")
			}
			for i, e := range s.Entries {
				if b, err := os.ReadFile(filepath.Join(e.key, "head")); err != nil || string(b) != heads[i] {
					t.Fatalf("%s head changed: %s %v", e.Tool, b, err)
				}
			}
		})
	}
}

func TestMountedCacheCapacity(t *testing.T) {
	if os.Getenv("BASALT_TEST_CACHE_MOUNT") == "" {
		t.Skip("requires a configured host cache filesystem")
	}
	const budget = int64(64 << 20)
	dir := t.TempDir()
	tree := filepath.Join(dir, "tree")
	must(t, os.Mkdir(tree, 0700))
	detach, err := mountScratch(t.Context(), dir, tree, DiskPlan{ImageBytes: budget, DataBytes: 48 << 20, Inodes: 4096})
	must(t, err)
	t.Cleanup(func() {
		if err := detach(); err != nil {
			t.Error(err)
		}
	})
	must(t, os.WriteFile(filepath.Join(tree, "lock"), []byte("fixture"), 0600))
	var fs unix.Statfs_t
	must(t, unix.Statfs(tree, &fs))
	if size := int64(fs.Blocks) * int64(fs.Bsize); size <= 0 || size > budget {
		t.Fatalf("filesystem capacity %d exceeds budget %d", size, budget)
	}
}

func TestMultiMountBudgetFitsWarmGenerations(t *testing.T) {
	for _, modes := range [][]string{{"locked", "locked"}, {"locked", "locked", "locked"}, {"readonly", "locked", "readonly"}} {
		var mounts []Mount
		var writers int64
		for _, mode := range modes {
			mounts = append(mounts, Mount{Mode: mode})
			if mode == "locked" {
				writers++
			}
		}
		p, err := Plan(mounts)
		must(t, err)
		n := int64(len(mounts))
		committed := n * (p.EntryBytes + 65536)
		if p.ReserveBytes+committed > min(p.Node, p.Tenant) || p.DataBytes != n*p.EntryBytes || p.Inodes < n*100000 || p.ReserveBytes-p.ImageBytes-writers*p.EntryBytes > 1<<20 {
			t.Fatalf("budget for %v: %+v", modes, p)
		}
	}
}

func TestFileDigestLimitsAndCancellation(t *testing.T) {
	ws := t.TempDir()
	f, err := os.Create(filepath.Join(ws, "lock"))
	must(t, err)
	defer f.Close()
	must(t, f.Truncate((8<<20)+1))
	if _, err = FileDigest(t.Context(), ws, nil)("lock"); err == nil {
		t.Fatal("accepted oversized lockfile")
	}
	must(t, f.Truncate(8 << 20))
	_, err = FileDigest(t.Context(), ws, nil)("lock")
	must(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = FileDigest(ctx, ws, nil)("lock"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
