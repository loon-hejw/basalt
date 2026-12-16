package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/sandbox/session"
)

func TestImplicitNativeCLIUsesCustomRootAndForceFlag(t *testing.T) {
	root := t.TempDir()
	m, err := session.OpenAt("", filepath.Join(root, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := id.New()
	if err != nil {
		t.Fatal(err)
	}
	spec := driver.Spec{ID: id, Driver: driver.Native, Mode: driver.ModeSession, Network: driver.NetNone, Storage: "local"}
	if err := storage.WriteJSON(m.TaskFile(id), session.Task{ID: id, State: "running", Storage: "local", Network: "none", Runtime: m.RuntimeVersion(), Workload: &session.Workload{Spec: spec}}, 0700, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(m.TaskFile(id)), "lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		cmd := NewRootCommand(root)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"sandbox"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}
	a, err := run("list")
	if err != nil {
		t.Fatal(err)
	}
	b, err := run("--driver", "native", "list")
	if err != nil || a != b || !bytes.Contains([]byte(a), []byte(id)) {
		t.Fatal(a, b, err)
	}
	if _, err = run("rm", id); err == nil {
		t.Fatal("removed running session without force")
	}
	if _, err = run("rm", id, "--force"); err != nil {
		t.Fatal(err)
	}
	if a, err = run("list"); err != nil || a != "[]\n" {
		t.Fatal(a, err)
	}
}
