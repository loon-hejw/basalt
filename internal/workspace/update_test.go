package workspace_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/snapshot"
	"github.com/hejw/basalt/internal/workspace"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func workingCopy(t *testing.T) workspace.Slot {
	t.Helper()
	dir := t.TempDir()
	work := filepath.Join(dir, "workspace")
	must(t, os.Mkdir(work, 0700))
	slot := workspace.Slot(filepath.Join(dir, "view"))
	must(t, slot.Adopt(work))
	return slot
}

func put(t *testing.T, s workspace.Slot, name, value string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(s.Work(), name), []byte(value), 0644))
}

func content(t *testing.T, s workspace.Slot, name, want string) {
	t.Helper()
	if data, err := os.ReadFile(filepath.Join(s.Work(), name)); err != nil || string(data) != want {
		t.Fatalf("%s: got %q, want %q (%v)", name, data, want, err)
	}
}

type objectFixture struct {
	mu      sync.Mutex
	objects map[string][]byte
	fail    string
}

func (f *objectFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.URL.Path
	data, ok := f.objects[key]
	etag := fmt.Sprintf("\"%x\"", md5.Sum(data))
	switch r.Method {
	case http.MethodGet:
		if !ok {
			http.Error(w, "missing", 404)
			return
		}
		w.Header().Set("ETag", etag)
		_, _ = w.Write(data)
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "interrupted", 400)
			return
		}
		if (f.fail == "archive" && strings.HasSuffix(key, ".tar.gz")) || (f.fail == "head" && strings.HasSuffix(key, "/HEAD")) {
			http.Error(w, "injected write failure", 400)
			return
		}
		if (r.Header.Get("If-None-Match") == "*" && ok) || (r.Header.Get("If-Match") != "" && r.Header.Get("If-Match") != etag) {
			w.WriteHeader(412)
			return
		}
		f.objects[key] = body
		if f.fail == "lost-ack" && strings.HasSuffix(key, "/HEAD") {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				panic(err)
			}
			conn.Close()
			return
		}
		w.Header().Set("ETag", fmt.Sprintf("\"%x\"", md5.Sum(body)))
	case http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(204)
	default:
		w.WriteHeader(405)
	}
}

func openStore(t *testing.T, p snapshot.Profile) snapshot.Backend {
	t.Helper()
	s, err := p.Open(t.Context())
	must(t, err)
	return s
}

func openS3Fixture(t *testing.T, fail string) (snapshot.Backend, *objectFixture) {
	t.Helper()
	f := &objectFixture{objects: map[string][]byte{}, fail: fail}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture-test")
	return openStore(t, snapshot.Profile{Bucket: "tasks", Region: "us-east-1", Endpoint: server.URL}), f
}

func TestFailedPublishPreservesDraftAndHead(t *testing.T) {
	for _, kind := range []string{"directory", "s3-archive", "s3-head"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			var p snapshot.Backend
			var fail, repair func()
			if kind == "directory" {
				dir := t.TempDir()
				lock := filepath.Join(dir, "HEAD.lock")
				p = openStore(t, snapshot.Profile{Directory: dir})
				fail = func() { must(t, os.Rename(lock, lock+".saved")); must(t, os.Mkdir(lock, 0700)) }
				repair = func() { must(t, os.Remove(lock)); must(t, os.Rename(lock+".saved", lock)) }
			} else {
				var f *objectFixture
				p, f = openS3Fixture(t, "")
				must(t, p.CheckConditions(ctx))
				fail = func() { f.mu.Lock(); f.fail = strings.TrimPrefix(kind, "s3-"); f.mu.Unlock() }
				repair = func() { f.mu.Lock(); f.fail = ""; f.mu.Unlock() }
			}
			save, syncReq := rpc.Request{Op: rpc.WorkspaceSave}, rpc.Request{Op: rpc.WorkspaceSync}
			a, b := workingCopy(t), workingCopy(t)
			put(t, a, "a", "complete")
			initial, err := rpc.UpdateWorkspace(ctx, p, a, save)
			must(t, err)
			put(t, a, "a", "pending")
			put(t, a, "b", "in same batch")
			fail()
			if _, err = rpc.UpdateWorkspace(ctx, p, a, save); err == nil {
				t.Fatal("failed publish reported success")
			}
			if base, err := a.Base(); err != nil || base != initial.Workspace.Revision {
				t.Fatalf("base changed: %q %v", base, err)
			}
			content(t, a, "a", "pending")
			_, err = rpc.UpdateWorkspace(ctx, p, b, syncReq)
			must(t, err)
			content(t, b, "a", "complete")
			if _, err = os.Stat(filepath.Join(b.Work(), "b")); !os.IsNotExist(err) {
				t.Fatalf("partial batch visible: %v", err)
			}
			repair()
			final, err := rpc.UpdateWorkspace(ctx, p, a, save)
			must(t, err)
			if final.Workspace.Revision == initial.Workspace.Revision {
				t.Fatal("retry failed to advance")
			}
			_, err = rpc.UpdateWorkspace(ctx, p, b, syncReq)
			must(t, err)
			content(t, b, "b", "in same batch")
		})
	}
}

func TestCorruptAndIncompleteCheckoutPreserveView(t *testing.T) {
	s := workingCopy(t)
	put(t, s, "draft", "private")
	data, err := os.CreateTemp(t.TempDir(), "bad")
	must(t, err)
	defer data.Close()
	_, err = data.Write(bytes.Repeat([]byte{0}, 32))
	must(t, err)
	_, err = data.Seek(0, 0)
	must(t, err)
	if s.Install(context.Background(), data, "") == nil {
		t.Fatal("accepted incomplete archive")
	}
	content(t, s, "draft", "private")
}

func TestLostS3CommitResponseLeavesReadableRevision(t *testing.T) {
	p, _ := openS3Fixture(t, "lost-ack")
	a, b := workingCopy(t), workingCopy(t)
	put(t, a, "report", "complete")
	ctx := context.Background()
	if _, err := rpc.UpdateWorkspace(ctx, p, a, rpc.Request{Op: rpc.WorkspaceSave}); err == nil {
		t.Fatal("expected lost response")
	}
	out, err := rpc.UpdateWorkspace(ctx, p, b, rpc.Request{Op: rpc.WorkspaceSync})
	must(t, err)
	content(t, b, "report", "complete")
	if retry, err := rpc.UpdateWorkspace(ctx, p, a, rpc.Request{Op: rpc.WorkspaceSave}); err != nil || retry.Workspace.Revision != out.Workspace.Revision {
		t.Fatalf("retry: %+v %v", retry, err)
	}
}

func TestDirectoryDeletionConflictsWithNewChild(t *testing.T) {
	p := openStore(t, snapshot.Profile{Directory: t.TempDir()})
	a, b := workingCopy(t), workingCopy(t)
	must(t, os.Mkdir(filepath.Join(a.Work(), "d"), 0755))
	put(t, a, "d/old", "old")
	update := func(slot workspace.Slot, save bool) *workspace.Report {
		r, err := workspace.Update(t.Context(), p, slot, workspace.Change{Save: save})
		must(t, err)
		return r
	}
	update(a, true)
	update(b, false)
	must(t, os.RemoveAll(filepath.Join(a.Work(), "d")))
	update(a, true)
	put(t, b, "d/new", "new")
	if r := update(b, true); r.Status != "conflict" || len(r.Conflicts) != 1 || r.Conflicts[0] != "d" {
		t.Fatalf("directory conflict: %+v", r)
	}
	content(t, b, "d/new", "new")
}

func TestCheckoutKeepsPrivateDirectorySymlinks(t *testing.T) {
	slot := workingCopy(t)
	deps := filepath.Join(slot.Work(), "node_modules")
	must(t, os.MkdirAll(filepath.Join(deps, "lib"), 0700))
	must(t, os.Symlink("lib", filepath.Join(deps, "alias")))
	f, err := os.CreateTemp(t.TempDir(), "view")
	must(t, err)
	defer f.Close()
	_, err = slot.Export(t.Context(), f)
	must(t, err)
	_, err = f.Seek(0, 0)
	must(t, err)
	must(t, slot.Install(t.Context(), f, ""))
	if link, err := os.Readlink(filepath.Join(deps, "alias")); err != nil || link != "lib" {
		t.Fatalf("private directory link: %q %v", link, err)
	}
}
