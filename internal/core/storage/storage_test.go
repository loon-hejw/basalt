package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestOversizedPinnedKeyWaitsForItsHolder(t *testing.T) {
	b := CacheBudget{Root: t.TempDir(), Tenant: 100 << 10, Node: 100 << 10, EntryLimit: 4096}
	keys := []string{"owner-key"}
	h, err := b.Reserve("owner", keys, 4096)
	must(t, err)
	dir := filepath.Join(b.Root, keys[0])
	must(t, os.Mkdir(dir, 0700))
	for i := range 28 {
		must(t, os.WriteFile(filepath.Join(dir, strconv.Itoa(i)), nil, 0600))
	}
	if _, err = b.Reserve("owner", keys, 4096); !errors.Is(err, ErrCacheBusy) {
		t.Fatalf("pinned key: %v", err)
	}
	must(t, h.Close())
	h, err = b.Reserve("owner", keys, 4096)
	must(t, err)
	defer h.Close()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oversized key was not reclaimed: %v", err)
	}
}

func TestDisjointCacheReservationsWaitForCapacity(t *testing.T) {
	b := CacheBudget{Root: t.TempDir(), Tenant: 300, Node: 1000}
	a, err := b.Reserve("owner", []string{"owner-a"}, 110)
	must(t, err)
	bb, err := b.Reserve("owner", []string{"owner-b"}, 110)
	must(t, err)
	defer bb.Close()
	if _, err = b.Reserve("owner", []string{"owner-c"}, 110); !errors.Is(err, ErrCacheBusy) {
		t.Fatalf("disjoint reservation: %v", err)
	}
	if _, err = b.Reserve("owner", []string{"owner-c"}, 301); !errors.Is(err, ErrCacheCapacity) {
		t.Fatalf("impossible reservation: %v", err)
	}
	must(t, a.Close())
	c, err := b.Reserve("owner", []string{"owner-c"}, 110)
	must(t, err)
	must(t, c.Close())
}

func TestAtomicReplacementPreservesPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "config")
	must(t, WriteJSON(path, []string{"initial", "initial"}, 0700, 0600))
	var wg sync.WaitGroup
	for _, v := range []string{"one", "two", "three"} {
		wg.Go(func() {
			for range 12 {
				if err := WriteJSON(path, []string{v, v}, 0755, 0644); err != nil {
					t.Error(err)
					return
				}
				var pair []string
				if err := ReadJSON(path, &pair); err != nil || len(pair) != 2 || pair[0] != pair[1] {
					t.Error(pair, err)
					return
				}
			}
		})
	}
	wg.Wait()
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, err)
	}
}

func TestPrivateStateRootUpgrade(t *testing.T) {
	for _, name := range []string{"services", "lost+found", "personal"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			must(t, os.Mkdir(filepath.Join(root, name), 0700))
			must(t, os.Chmod(root, 0755))
			if err := PrivateStateRoot(root); (err == nil) != (name == "services") {
				t.Fatalf("upgrade %s: %v", name, err)
			}
			info, err := os.Stat(root)
			must(t, err)
			if (info.Mode().Perm() == 0700) != (name == "services") {
				t.Fatal(info.Mode())
			}
		})
	}
}
