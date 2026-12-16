package cluster

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/workspace"
)

func TestMergeForkFromAnotherWorkerPreservesParentDraft(t *testing.T) {
	child := Task{ID: "0123456789abcdef01234567", Node: "child"}
	parent := Task{ID: "0123456789abcdef01234568", Node: "parent"}
	child.ForkParent = parent.ID
	childView, parentView := workspace.Directory(t.TempDir()), workspace.Directory(t.TempDir())
	checkpoint := filepath.Join(t.TempDir(), "base.tar.gz")
	write := func(view workspace.Directory, path, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(string(view), path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(parentView, "shared", "initial")
	f, err := os.Create(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	_, err = parentView.Export(t.Context(), f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	write(parentView, "parent-only", "parent")
	write(childView, "shared", "child")
	s := server{cfg: ServerConfig{Workers: map[string]string{}}, clients: map[string]*http.Client{}}
	connect := func(task Task, view workspace.Directory, base string) {
		mux := http.NewServeMux()
		mux.HandleFunc("/internal/fork-files/{driver}/{id}/{part}", func(w http.ResponseWriter, r *http.Request) {
			if task.ID != r.PathValue("id") {
				http.NotFound(w, r)
				return
			}
			serveForkFiles(w, r, view, base)
		})
		node := httptest.NewTLSServer(mux)
		t.Cleanup(node.Close)
		s.cfg.Workers[task.Node], s.clients[task.Node] = node.URL, node.Client()
	}
	connect(child, childView, checkpoint)
	connect(parent, parentView, "")
	w := httptest.NewRecorder()
	if err = s.mergeRemote(t.Context(), w, parent, child); err != nil || w.Code != 200 {
		t.Fatal(w.Code, err)
	}
	for path, want := range map[string]string{"shared": "child", "parent-only": "parent"} {
		data, err := os.ReadFile(filepath.Join(string(parentView), path))
		if err != nil || string(data) != want {
			t.Fatal(path, string(data), err)
		}
	}
	write(parentView, "shared", "parent's newer draft")
	w = httptest.NewRecorder()
	if err = s.mergeRemote(t.Context(), w, parent, child); err != nil || w.Code != 409 {
		t.Fatal(w.Code, err)
	}
	data, err := os.ReadFile(filepath.Join(string(parentView), "shared"))
	if err != nil || string(data) != "parent's newer draft" {
		t.Fatal(string(data), err)
	}
}

func TestMergeScratchSharesCapacityAndHandlesOlderWorkers(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead {
				t.Errorf("unexpected request %s", r.Method)
			}
			if legacy {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("X-Basalt-Fork-Bytes", "16384")
			w.Header().Set("X-Basalt-Fork-Paths", "4")
		}))
		view := func() remoteForkView {
			return remoteForkView{url: node.URL + "/", client: node.Client(), budget: map[string]filetree.ArchiveUsage{}}
		}
		c, p := view(), view()
		n, err := mergeScratch(t.Context(), c, p)
		node.Close()
		if err != nil || n <= 0 || legacy && n != forkCapacity || !legacy && 2*n > forkCapacity {
			t.Fatalf("legacy=%v, capacity=%d err=%v", legacy, n, err)
		}
	}
}
