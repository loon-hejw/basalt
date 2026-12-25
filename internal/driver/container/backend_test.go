package container

import (
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/sandbox/session"
	"github.com/hejw/basalt/internal/state"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestServiceRecognizesHistoricalNamedVolume(t *testing.T) {
	root := t.TempDir()
	b := &Backend{Store: state.NewStore(root)}
	const key = "123456789abcdef012345678"
	must(t, storage.WriteJSON(b.servicePath(key), map[string]any{"mounts": []map[string]string{
		{"source": filepath.Join(root, "volumes", "shared"), "target": "/data"},
		{"source": filepath.Join(root, "volumes", ".v2", "bind"), "target": "/other"},
	}}, 0700, 0600))
	if saved, err := b.service(key); err != nil || len(saved.Mounts) != 2 || !saved.Mounts[0].Named || saved.Mounts[1].Named {
		t.Fatalf("legacy mounts: %+v, %v", saved.Mounts, err)
	}
}

func TestInspectAndListLeavePersistedStateUntouched(t *testing.T) {
	root := t.TempDir()
	m, err := session.OpenAt("", filepath.Join(root, "sessions"))
	must(t, err)
	st := state.NewStore(root)
	b := New(st, m)
	c := state.Container{ID: "abcdabcdabcd", Status: state.StatusRunning}
	must(t, st.Save(&c))
	if v, err := b.Inspect(t.Context(), c.ID); err != nil || v.State != state.StatusExited {
		t.Fatal(v, err)
	}
	if list, err := b.List(t.Context()); err != nil || len(list) != 1 || list[0].State != state.StatusExited {
		t.Fatal(list, err)
	}
	if saved, err := st.Load(c.ID); err != nil || saved.Status != state.StatusRunning {
		t.Fatal(saved, err)
	}
}
