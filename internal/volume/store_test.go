package volume

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStorePath(t *testing.T) {
	s := NewStore("/var/lib/basalt")
	if got := s.Path("data"); got != "/var/lib/basalt/volumes/.v2/data" {
		t.Errorf("Path = %q", got)
	}
}

func TestDefaultStoreRoot(t *testing.T) {
	if s := DefaultStore(); s.Root != "/var/lib/basalt" {
		t.Errorf("DefaultStore root = %q", s.Root)
	}
}

func TestCreateListRemove(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "lib"))

	if err := s.Create("vol1"); err != nil {
		t.Fatalf("Create vol1: %v", err)
	}
	if err := s.Create("vol2"); err != nil {
		t.Fatalf("Create vol2: %v", err)
	}
	// Create is idempotent.
	if err := s.Create("vol1"); err != nil {
		t.Fatalf("Create vol1 again: %v", err)
	}

	// The volume dir exists.
	if _, err := os.Stat(s.Path("vol1")); err != nil {
		t.Errorf("vol1 dir missing: %v", err)
	}

	list, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 {
		t.Errorf("expected 2 volumes, got %d (%v)", len(list), list)
	}

	if err := s.Remove("vol1", func() error { return nil }); err != nil {
		t.Fatalf("Remove vol1: %v", err)
	}
	if _, err := os.Stat(s.Path("vol1")); !os.IsNotExist(err) {
		t.Errorf("vol1 dir should be gone after Remove")
	}

	list, _ = s.List()
	if len(list) != 1 || list[0] != "vol2" {
		t.Errorf("after remove expected [vol2], got %v", list)
	}
}

func TestListEmpty(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "lib"))
	list, err := s.List()
	if err != nil {
		t.Fatalf("List on empty: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("expected 0, got %d", len(list))
	}
}

func TestVolumeOperationsValidateNames(t *testing.T) {
	s := NewStore(t.TempDir())
	if err := s.Create("data-1.v2"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", ".", "..", "a/b", "/absolute"} {
		if err := s.Create(name); err == nil {
			t.Errorf("Create(%q) succeeded", name)
		}
		if err := s.Remove(name, func() error { return nil }); err == nil {
			t.Errorf("Remove(%q) succeeded", name)
		}
		if name != "" && !filepath.IsAbs(name) {
			if _, err := s.Resolve(name + ":/data"); err == nil {
				t.Errorf("Resolve(%q) succeeded", name)
			}
		}
	}
	if err := os.Symlink(s.Path("data-1.v2"), s.Path("alias")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve("alias:/data"); err == nil {
		t.Fatal("accepted symlink as a named volume")
	}
	if _, err := os.Stat(s.Path("data-1.v2")); err != nil {
		t.Fatal(err)
	}
}
