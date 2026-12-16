package rpc

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/policy"
)

func TestWorkspaceResourceObeysReadPolicyAcrossDirectoryNames(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "private"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	p := &policy.Policy{DenyRead: []string{"/workspace/private"}}
	list := func(path string) (Result, error) {
		return DirectoryTree(root, Request{Op: OpTree, Path: path}, p.PermitsRead)
	}
	result, err := list(".")
	if err != nil {
		t.Fatal(err)
	}
	var page TreePage
	if err = json.Unmarshal(result.Data, &page); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(page.Entries, []TreeEntry{{Name: "alias", Kind: "symlink"}}) {
		t.Fatal(page.Entries)
	}
	for _, path := range []string{"private", "alias"} {
		if _, err := list(path); err == nil {
			t.Errorf("listed protected directory through %q", path)
		}
	}
}

func TestReadExecStreamRequiresTerminalResult(t *testing.T) {
	for _, raw := range []string{`{"channel":"result","result":null}`, `{"channel":"result"}`} {
		if err := ReadExecStream(strings.NewReader(raw), nil, nil, &Result{}); err == nil {
			t.Fatal(raw)
		}
	}
}

func TestLogRotationKeepsMostRecent(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "exec-logs")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Older generations can all have a later, identical mtime after a clock adjustment.
	when := time.Now().AddDate(1, 0, 0).Truncate(24 * time.Hour)
	for i := range 1001 {
		name := filepath.Join(dir, fmt.Sprintf("%024x.json", i))
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, when, when); err != nil {
			t.Fatal(err)
		}
	}
	res, err := RecordExec(parent, func() (Result, error) { return Result{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1000 {
		t.Fatalf("logs=%d, %v", len(files), err)
	}
	if _, err := os.Stat(filepath.Join(dir, fmt.Sprintf("%024x.json", 0))); !os.IsNotExist(err) {
		t.Fatal("oldest log retained", err)
	}
	if _, err := ExecutionLogs(parent, Request{Op: OpLog, Path: res.ExecutionID}); err != nil {
		t.Fatal(err)
	}
}
