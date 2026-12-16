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
	_, err := Open(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "runtime/sources.lock") {
		t.Fatalf("missing bundled runtime: %v", err)
	}
}

func TestNativeExecOptionsAndStageInput(t *testing.T) {
	bundle := t.TempDir()
	bin := filepath.Join(bundle, "runtime", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "runtime", "sources.lock"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"env": "/usr/bin/env", "sh": "/bin/sh"} {
		if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	m, err := Open(bundle)
	if err != nil {
		t.Fatal(err)
	}
	m.profiles = map[string]snapshot.Profile{"z": {}, "a": {}}
	if got := m.Profiles(); !slices.Equal(got, []string{"a", "local", "z"}) {
		t.Fatal(got)
	}
	key, err := id.New()
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	w := &Workload{Spec: driver.Spec{ID: key, Tenant: "test", Mode: driver.ModeJob, Network: driver.NetNone}}
	if err := m.CreateAssigned(ctx, key, "local", "none", nil, w); err != nil {
		t.Fatal(err)
	}
	if err := m.Lifecycle(ctx, "start", key, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(m.path(key), "workspace", "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	res, err := m.Call(ctx, key, rpc.Request{Op: rpc.OpExec, WorkingDir: "/workspace/sub", Env: []string{"LABEL=from-call"}, Args: []string{"/bin/sh", "-c", `printf '%s/%s' "${PWD##*/}" "$LABEL"`}})
	if err != nil || res.ExitCode != 0 || res.Stdout != "sub/from-call" {
		t.Fatal(res, err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { m.ServeStage(w, r, key) }))
	defer srv.Close()
	cmd := rpc.StageCommand{Args: []string{"/bin/sh", "-c", `read -r line && printf '%s' "$line"`}, Stdin: strings.NewReader("stage-stdin\n")}
	var out bytes.Buffer
	code, err := (rpc.StageClient{URL: srv.URL, HTTP: srv.Client()}).Run(ctx, cmd, "", &out, io.Discard)
	if err != nil || code != 0 || out.String() != "stage-stdin" {
		t.Fatal(code, out.String(), err)
	}
}
