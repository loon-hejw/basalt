package container

import (
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/sandbox/session"
	"github.com/hejw/basalt/internal/state"
)

func TestServiceRecognizesHistoricalNamedVolume(t *testing.T) {
	root := t.TempDir()
	b := &Backend{Store: state.NewStore(root)}
	key := "123456789abcdef012345678"
	spec := map[string]any{"mounts": []map[string]string{
		{"source": filepath.Join(root, "volumes", "shared"), "target": "/data"},
		{"source": filepath.Join(root, "volumes", ".v2", "bind"), "target": "/other"},
	}}
	if err := storage.WriteJSON(b.servicePath(key), spec, 0700, 0600); err != nil {
		t.Fatal(err)
	}
	saved, err := b.service(key)
	if err != nil || len(saved.Mounts) != 2 || !saved.Mounts[0].Named || saved.Mounts[1].Named {
		t.Fatalf("legacy mounts: %+v, %v", saved.Mounts, err)
	}
}

func TestInspectAndListLeavePersistedStateUntouched(t *testing.T) {
	root := t.TempDir()
	m, err := session.OpenAt("", filepath.Join(root, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	st := state.NewStore(root)
	b := New(st, m)
	c := state.Container{ID: "abcdabcdabcd", Status: state.StatusRunning}
	if err := st.Save(&c); err != nil {
		t.Fatal(err)
	}
	v, err := b.Inspect(t.Context(), c.ID)
	if err != nil || v.State != state.StatusExited {
		t.Fatal(v, err)
	}
	list, err := b.List(t.Context())
	if err != nil || len(list) != 1 || list[0].State != state.StatusExited {
		t.Fatal(list, err)
	}
	saved, err := st.Load(c.ID)
	if err != nil || saved.Status != state.StatusRunning {
		t.Fatal(saved, err)
	}
}
