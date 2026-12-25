package state

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStoreCRUD(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "lib"))
	if list, err := s.List(); err != nil || len(list) != 0 {
		t.Fatalf("empty List: %v %v", list, err)
	}
	if _, err := s.Load("nope"); err == nil {
		t.Error("expected error loading missing container")
	}
	c := &Container{ID: "abc123", Name: "web", Image: "alpine:latest", Cmd: []string{"/bin/sh"}, Status: StatusRunning, PID: 4242, CgroupID: "abc123"}
	if err := s.Save(c); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := s.Load("abc123")
	if err != nil || got.Name != "web" || got.Image != "alpine:latest" || got.Status != StatusRunning || got.PID != 4242 || len(got.Cmd) != 1 || got.Cmd[0] != "/bin/sh" {
		t.Fatalf("Load mismatch: %+v (%v)", got, err)
	}
	for _, id := range []string{"aaa", "bbb"} {
		if err := s.Save(&Container{ID: id, Status: StatusRunning}); err != nil {
			t.Fatal(err)
		}
	}
	if list, err := s.List(); err != nil || len(list) != 3 {
		t.Fatalf("List: %v %v", len(list), err)
	}
	if err := s.Remove("abc123"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := s.Load("abc123"); err == nil {
		t.Error("expected container gone after Remove")
	}
}

func TestRefresh(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
		pid            int
	}{
		{"dead-running", StatusRunning, StatusExited, 2147483646},
		{"alive-running", StatusRunning, StatusRunning, os.Getpid()},
		{"already-exited", StatusExited, StatusExited, 2147483646},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Container{ID: tc.name, Status: tc.in, PID: tc.pid}
			if err := Refresh(c); err != nil {
				t.Fatal(err)
			}
			if c.Status != tc.want {
				t.Errorf("got %q, want %q", c.Status, tc.want)
			}
		})
	}
}
