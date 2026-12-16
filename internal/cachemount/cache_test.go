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

func TestGenerationsScopeAndWriterLock(t *testing.T) {
	base, ws := t.TempDir(), t.TempDir()
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	lockfile := filepath.Join(ws, "requirements.txt")
	write(lockfile, "first")
	scope := Scope{Tenant: "red", Owner: "alice", Project: "sample", Runtime: "python3"}
	mount := Mount{Tool: "pip", Mode: "locked", Lockfile: "requirements.txt"}
	acquire := func(ctx context.Context, scope Scope, m Mount) (*Set, error) {
		return Acquire(ctx, base, scope, []Mount{m}, FileDigest(t.Context(), ws, nil))
	}
	open := func(scope Scope, m Mount) *Set {
		t.Helper()
		s, err := acquire(t.Context(), scope, m)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	read := func(s *Set) (string, error) {
		b, e := os.ReadFile(filepath.Join(s.Entries[0].Dir, "wheel"))
		return string(b), e
	}
	s := open(scope, mount)
	write(filepath.Join(s.Entries[0].Dir, "wheel"), "old")
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Millisecond)
	defer cancel()
	if _, err := acquire(ctx, scope, mount); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := s.Publish(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(scope, mount)
	write(filepath.Join(s.Entries[0].Dir, "wheel"), "aborted")
	write(lockfile, "changed")
	if err := s.Publish(); err == nil {
		t.Fatal("cache published with a different lockfile")
	}
	write(lockfile, "first")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(filepath.Join(ws, "go.sum"), []byte("lock"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"a", "b"} {
		s, err := Acquire(t.Context(), base, Scope{Project: "p"}, []Mount{{Tool: "gomod", Mode: "locked", Lockfile: "go.sum"}}, FileDigest(t.Context(), ws, nil))
		if err != nil {
			t.Fatal(err)
		}
		e := s.Entries[0]
		if err = os.WriteFile(filepath.Join(e.Dir, "module"), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if err = s.Publish(); err != nil {
			t.Fatal(err)
		}
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
		generations, err := filepath.Glob(filepath.Join(e.key, "*.tar.gz"))
		if err != nil || len(generations) != 1 {
			t.Fatal(generations, err)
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
				e := Lease{Mount: Mount{Tool: tool, Mode: "locked", Lockfile: tool}, key: t.TempDir(), Dir: t.TempDir(), digest: "lock"}
				s.Entries = append(s.Entries, e)
			}
			if err := s.Publish(); err != nil {
				t.Fatal(err)
			}
			var heads []string
			for _, e := range s.Entries {
				b, err := os.ReadFile(filepath.Join(e.key, "head"))
				if err != nil {
					t.Fatal(err)
				}
				heads = append(heads, string(b))
				if err = os.WriteFile(filepath.Join(e.Dir, "package"), []byte("changed"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			second := s.Entries[1]
			if failure == "pack" {
				if err := os.Truncate(filepath.Join(second.Dir, "package"), s.EntryBytes+1); err != nil {
					t.Fatal(err)
				}
			} else {
				// Inject a failed second rename after preparation and the final digest check.
				s.digest = func(name string) (string, error) {
					if name == second.Lockfile {
						files, err := filepath.Glob(filepath.Join(second.key, ".publish-*", "next"))
						if err != nil {
							return "", err
						}
						if len(files) == 1 {
							return "lock", os.Remove(files[0])
						}
					}
					return "lock", nil
				}
			}
			if err := s.Publish(); err == nil {
				t.Fatal("expected publication error")
			}
			for i, e := range s.Entries {
				b, err := os.ReadFile(filepath.Join(e.key, "head"))
				if err != nil || string(b) != heads[i] {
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
	if err := os.Mkdir(tree, 0700); err != nil {
		t.Fatal(err)
	}
	detach, err := mountScratch(t.Context(), dir, tree, DiskPlan{ImageBytes: budget, DataBytes: 48 << 20, Inodes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := detach(); err != nil {
			t.Error(err)
		}
	})
	if err := os.WriteFile(filepath.Join(tree, "lock"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(tree, &fs); err != nil {
		t.Fatal(err)
	}
	size := int64(fs.Blocks) * int64(fs.Bsize)
	if size <= 0 || size > budget {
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
		if err != nil {
			t.Fatal(err)
		}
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
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = f.Truncate((8 << 20) + 1); err != nil {
		t.Fatal(err)
	}
	if _, err = FileDigest(t.Context(), ws, nil)("lock"); err == nil {
		t.Fatal("accepted oversized lockfile")
	}
	if err = f.Truncate(8 << 20); err != nil {
		t.Fatal(err)
	}
	if _, err = FileDigest(t.Context(), ws, nil)("lock"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = FileDigest(ctx, ws, nil)("lock"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
