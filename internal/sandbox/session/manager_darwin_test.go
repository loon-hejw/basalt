package session

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/snapshot"
)

func TestMacRequiresItsOwnRuntime(t *testing.T) {
	if _, err := Open(t.TempDir()); err == nil || !strings.Contains(err.Error(), "runtime/sources.lock") {
		t.Fatalf("missing bundled runtime: %v", err)
	}
}

func TestNativeExecOptionsAndStageInput(t *testing.T) {
	bundle := t.TempDir()
	bin := filepath.Join(bundle, "runtime", "bin")
	must(t, os.MkdirAll(bin, 0700))
	must(t, os.WriteFile(filepath.Join(bundle, "runtime", "sources.lock"), []byte("fixture"), 0600))
	for name, target := range map[string]string{"env": "/usr/bin/env", "sh": "/bin/sh"} {
		must(t, os.Symlink(target, filepath.Join(bin, name)))
	}
	m, err := Open(bundle)
	must(t, err)
	m.profiles = map[string]snapshot.Profile{"z": {}, "a": {}}
	if got := m.Profiles(); !slices.Equal(got, []string{"a", "local", "z"}) {
		t.Fatal(got)
	}
	key, err := id.New()
	must(t, err)
	ctx := t.Context()
	w := &Workload{Spec: driver.Spec{ID: key, Tenant: "test", Mode: driver.ModeJob, Network: driver.NetNone}}
	must(t, m.CreateAssigned(ctx, key, "local", "none", nil, w))
	must(t, m.Lifecycle(ctx, "start", key, ""))
	must(t, os.Mkdir(filepath.Join(m.path(key), "workspace", "sub"), 0700))
	if res, err := m.Call(ctx, key, rpc.Request{Op: rpc.OpExec, WorkingDir: "/workspace/sub", Env: []string{"LABEL=from-call"}, Args: []string{"/bin/sh", "-c", `printf '%s/%s' "${PWD##*/}" "$LABEL"`}}); err != nil || res.ExitCode != 0 || res.Stdout != "sub/from-call" {
		t.Fatal(res, err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { m.ServeStage(w, r, key) }))
	defer srv.Close()
	cmd := rpc.StageCommand{Args: []string{"/bin/sh", "-c", `read -r line && printf '%s' "$line"`}, Stdin: strings.NewReader("stage-stdin\n")}
	var out bytes.Buffer
	if code, err := (rpc.StageClient{URL: srv.URL, HTTP: srv.Client()}).Run(ctx, cmd, "", &out, io.Discard); err != nil || code != 0 || out.String() != "stage-stdin" {
		t.Fatal(code, out.String(), err)
	}
}

func TestNativeWorkspacePaths(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	sub := filepath.Join(root, "sub")
	must(t, os.Mkdir(sub, 0700))
	for path, want := range map[string]string{"": root, "/workspace": root, "/workspace/sub": sub} {
		if got, err := nativeWorkingDir(root, path); err != nil || got != want {
			t.Errorf("%q: %s, %v", path, got, err)
		}
	}
	must(t, os.Symlink(t.TempDir(), filepath.Join(root, "alias")))
	for _, path := range []string{"/workspace/missing", "/workspace/alias", "/tmp", "/workspace/../dir"} {
		if _, err := nativeWorkingDir(root, path); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
}
