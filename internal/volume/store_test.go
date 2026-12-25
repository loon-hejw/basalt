package volume

import (
	"os"
	"path/filepath"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestStoreBasicsAndLifecycle(t *testing.T) {
	if got := NewStore("/var/lib/basalt").Path("data"); got != "/var/lib/basalt/volumes/.v2/data" {
		t.Errorf("Path = %q", got)
	}
	if s := DefaultStore(); s.Root != "/var/lib/basalt" {
		t.Errorf("DefaultStore root = %q", s.Root)
	}

	s := NewStore(filepath.Join(t.TempDir(), "lib"))
	if list, err := s.List(); err != nil || len(list) != 0 {
		t.Fatalf("empty List: %v %v", list, err)
	}
	for _, n := range []string{"vol1", "vol2", "vol1"} {
		must(t, s.Create(n))
	}
	if _, err := os.Stat(s.Path("vol1")); err != nil {
		t.Errorf("vol1 dir missing: %v", err)
	}
	if list, err := s.List(); err != nil || len(list) != 2 {
		t.Fatalf("List: %v %v", list, err)
	}
	must(t, s.Remove("vol1", func() error { return nil }))
	if _, err := os.Stat(s.Path("vol1")); !os.IsNotExist(err) {
		t.Errorf("vol1 dir should be gone after Remove")
	}
	if list, _ := s.List(); len(list) != 1 || list[0] != "vol2" {
		t.Errorf("after remove expected [vol2], got %v", list)
	}
}

func TestVolumeOperationsValidateNames(t *testing.T) {
	s := NewStore(t.TempDir())
	must(t, s.Create("data-1.v2"))
	for _, name := range []string{"", ".", "..", "a/b", "/absolute"} {
		if s.Create(name) == nil {
			t.Errorf("Create(%q) succeeded", name)
		}
		if s.Remove(name, func() error { return nil }) == nil {
			t.Errorf("Remove(%q) succeeded", name)
		}
		if name != "" && !filepath.IsAbs(name) {
			if _, err := s.Resolve(name + ":/data"); err == nil {
				t.Errorf("Resolve(%q) succeeded", name)
			}
		}
	}
	must(t, os.Symlink(s.Path("data-1.v2"), s.Path("alias")))
	if _, err := s.Resolve("alias:/data"); err == nil {
		t.Fatal("accepted symlink as a named volume")
	}
	if _, err := os.Stat(s.Path("data-1.v2")); err != nil {
		t.Fatal(err)
	}
}

func TestResolve(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "lib"))
	m, err := s.Resolve("/host/data:/data")
	must(t, err)
	if m.Source != "/host/data" || m.Target != "/data" {
		t.Errorf("got %+v, want {/host/data /data}", m)
	}
	m, err = s.Resolve("myvol:/data")
	must(t, err)
	if m.Source != s.Path("myvol") || m.Target != "/data" {
		t.Errorf("got %+v", m)
	}
	if fi, err := os.Stat(s.Path("myvol")); err != nil || !fi.IsDir() {
		t.Errorf("named volume dir not created: %v", err)
	}
	for _, spec := range []string{"", "/data", "name:data", "name:", ":/data"} {
		if _, err := s.Resolve(spec); err == nil {
			t.Errorf("Resolve(%q) expected error, got nil", spec)
		}
	}
}
