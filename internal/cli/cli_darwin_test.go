package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/sandbox/session"
)

func TestMacLocalAndLinuxOnlyCommands(t *testing.T) {
	ciCmd := NewCIRootCommand(t.TempDir())
	for _, args := range [][]string{{"container", "run"}, {"container", "volume", "ls"}, {"run", "missing.yaml"}} {
		ciCmd.SetArgs(args)
		if err := ciCmd.Execute(); !errors.Is(err, runtime.ErrRequiresLinux) {
			t.Errorf("%v returned %v, want Linux host error", args, err)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	if store, err := openImageStore(""); err != nil || store.Root != filepath.Join(home, "Library", "Application Support", "basalt") {
		t.Fatalf("macOS image store: %v, %v", store, err)
	}
	for _, args := range [][]string{{"ci", "registry", "images"}, {"ci", "registry", "image", "prune"}, {"sandbox", "--help"}, {"sandbox", "server", "--help"}, {"sandbox", "worker", "--help"}, {"sandbox", "router", "--help"}} {
		cmd := NewRootCommand("")
		cmd.SetArgs(args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		must(t, cmd.Execute())
	}
}

func TestImplicitNativeCLIUsesCustomRootAndForceFlag(t *testing.T) {
	root := t.TempDir()
	m, err := session.OpenAt("", filepath.Join(root, "sessions"))
	must(t, err)
	sid, err := id.New()
	must(t, err)
	spec := driver.Spec{ID: sid, Driver: driver.Native, Mode: driver.ModeSession, Network: driver.NetNone, Storage: "local"}
	must(t, storage.WriteJSON(m.TaskFile(sid), session.Task{ID: sid, State: "running", Storage: "local", Network: "none", Runtime: m.RuntimeVersion(), Workload: &session.Workload{Spec: spec}}, 0700, 0600))
	must(t, os.WriteFile(filepath.Join(filepath.Dir(m.TaskFile(sid)), "lock"), nil, 0600))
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
	must(t, err)
	if b, err := run("--driver", "native", "list"); err != nil || a != b || !bytes.Contains([]byte(a), []byte(sid)) {
		t.Fatal(a, b, err)
	}
	if _, err = run("rm", sid); err == nil {
		t.Fatal("removed running session without force")
	}
	_, err = run("rm", sid, "--force")
	must(t, err)
	if a, err = run("list"); err != nil || a != "[]\n" {
		t.Fatal(a, err)
	}
}
