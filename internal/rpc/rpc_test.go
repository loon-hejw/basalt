package rpc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/policy"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestStreamToolAdmissionAndAbort(t *testing.T) {
	for _, emit := range []bool{false, true} {
		w := httptest.NewRecorder()
		var late io.Writer
		failure := errors.New("interrupted")
		err := StreamTool(t.Context(), w, func(_ context.Context, stdout, _ io.Writer) (Result, error) {
			late = stdout
			if emit {
				_, err := io.WriteString(stdout, "hi")
				must(t, err)
			}
			return Result{}, failure
		})
		if _, e := io.WriteString(late, "late"); !errors.Is(e, io.ErrClosedPipe) {
			t.Fatal(e)
		}
		if !emit {
			if !errors.Is(err, failure) || w.Body.Len() != 0 {
				t.Fatal(err, w.Body)
			}
			continue
		}
		var res Result
		if err != nil || ReadExecStream(w.Body, io.Discard, io.Discard, &res) != nil || !res.OutcomeUnknown || res.Error != failure.Error() {
			t.Fatal(err, res)
		}
	}
	for _, raw := range []string{`{"channel":"result","result":null}`, `{"channel":"result"}`} {
		if err := ReadExecStream(strings.NewReader(raw), nil, nil, &Result{}); err == nil {
			t.Fatal(raw)
		}
	}
}

type brokenStream struct{ *httptest.ResponseRecorder }

func (w brokenStream) Write(b []byte) (int, error) {
	n, _ := w.ResponseRecorder.Write(b[:1])
	return n, io.ErrClosedPipe
}

func TestStreamToolAbortsCommittedResponseOnWriteError(t *testing.T) {
	w := brokenStream{httptest.NewRecorder()}
	defer func() {
		if r := recover(); r != http.ErrAbortHandler || strings.Contains(w.Body.String(), "error") {
			t.Fatalf("abort=%v body=%s", r, w.Body)
		}
	}()
	_ = StreamTool(t.Context(), w, func(context.Context, io.Writer, io.Writer) (Result, error) { return Result{}, nil })
}

func TestValidateGUIPackagesStageAndWorkspace(t *testing.T) {
	mustJSON := func(v any) []byte { b, err := json.Marshal(v); must(t, err); return b }
	for _, r := range []Request{
		{Op: OpGUIScreenshot},
		{Op: OpGUIScreenshot, Data: mustJSON(GUIScreenshotRequest{Format: "webp", Quality: 80, Scale: 0.5})},
		{Op: OpGUIPointer, Data: mustJSON(GUIPointerRequest{Action: "click", X: 640, Y: 400})},
		{Op: OpGUIKeyboard, Data: mustJSON(GUIKeyboardRequest{Action: "hotkey", Keys: []string{"ctrl", "c"}})},
		{Op: OpGUITouch, Data: mustJSON(GUITouchRequest{Action: "swipe", X: 100, Y: 800, ToX: 100, ToY: 200, DurationMS: 300})},
		{Op: OpGUIUITree, Data: mustJSON(GUIUITreeRequest{MaxDepth: 16})},
		{Op: OpMobileApp, Data: mustJSON(MobileAppRequest{Action: "launch", Package: "com.example.app"})},
		{Op: OpMobileSensor, Data: mustJSON(MobileSensorRequest{Sensor: "gps", Latitude: 37.7749, Longitude: -122.4194})},
	} {
		must(t, r.ValidateTool())
	}
	for _, r := range []Request{
		{Op: OpGUIScreenshot, Data: mustJSON(GUIScreenshotRequest{Format: "bmp"})},
		{Op: OpGUIPointer, Data: mustJSON(GUIPointerRequest{Action: "click", X: -1, Y: 10})},
		{Op: OpGUIKeyboard, Data: mustJSON(GUIKeyboardRequest{Action: "type_text", Text: "a\x00b"})},
		{Op: OpGUITouch, Data: mustJSON(GUITouchRequest{Action: "swipe", DurationMS: 999999})},
		{Op: OpMobileApp, Data: mustJSON(MobileAppRequest{Action: "launch", Package: "com.app;rm -rf /"})},
		{Op: OpMobileSensor, Data: mustJSON(MobileSensorRequest{Sensor: "gps", Latitude: 120, Longitude: 0})},
		{Op: OpInstall, Args: []string{"curl"}},
	} {
		if r.ValidateTool() == nil {
			t.Fatalf("expected %s to fail", r.Op)
		}
	}
	for _, arg := range []string{"-o", "./local.deb", "/usr/bin/sh", "a b", "https://example.org/pkg", ""} {
		if ValidatePackages([]string{arg}) == nil {
			t.Errorf("accepted package %q", arg)
		}
	}
	must(t, ValidatePackages([]string{"python3-dev", "libstdc++6"}))

	for _, name := range []string{"/workspace", "/build", "/build directory"} {
		must(t, (StageCommand{Args: []string{"true"}, WorkspaceAt: name, WorkingDir: name}).Validate())
	}
	for _, name := range []string{"/", "/proc", "/dev", "/sys", "/run", "/cache", "/tmp", "/home", "/workspace/src", "/build/work", "/build/../src", "/build/"} {
		if (StageCommand{Args: []string{"true"}, WorkspaceAt: name, WorkingDir: name}).Validate() == nil {
			t.Errorf("accepted workspace mount %q", name)
		}
	}
	must(t, (StageCommand{Args: []string{"true"}, WorkingDir: "/workspace/src"}).Validate())

	if WorkspaceFilesPath != "/project-files" || OpWorkspaceEnabled != "project_enabled" || OpWorkspacePrepare != "project_prepare" {
		t.Fatal("deployed guest protocol changed")
	}
	for _, op := range []string{"workspace_save", "workspace_sync"} {
		var req Request
		must(t, json.Unmarshal(mustJSON(map[string]string{"op": op}), &req))
		if !req.IsWorkspace() || req.ValidateTool() != nil {
			t.Fatalf("legacy request failed: %+v", req)
		}
	}
}

func TestWorkspaceResourceAndLogRotation(t *testing.T) {
	dir := t.TempDir()
	must(t, os.Mkdir(filepath.Join(dir, "private"), 0700))
	must(t, os.Symlink("private", filepath.Join(dir, "alias")))
	root, err := os.OpenRoot(dir)
	must(t, err)
	defer root.Close()
	p := &policy.Policy{DenyRead: []string{"/workspace/private"}}
	list := func(path string) (Result, error) {
		return DirectoryTree(root, Request{Op: OpTree, Path: path}, p.PermitsRead)
	}
	res, err := list(".")
	must(t, err)
	var page TreePage
	must(t, json.Unmarshal(res.Data, &page))
	if !slices.Equal(page.Entries, []TreeEntry{{Name: "alias", Kind: "symlink"}}) {
		t.Fatal(page.Entries)
	}
	for _, pth := range []string{"private", "alias"} {
		if _, err := list(pth); err == nil {
			t.Errorf("listed protected directory through %q", pth)
		}
	}

	parent := t.TempDir()
	logDir := filepath.Join(parent, "exec-logs")
	must(t, os.Mkdir(logDir, 0700))
	when := time.Now().AddDate(1, 0, 0).Truncate(24 * time.Hour)
	for i := range 1001 {
		name := filepath.Join(logDir, fmt.Sprintf("%024x.json", i))
		must(t, os.WriteFile(name, nil, 0600))
		must(t, os.Chtimes(name, when, when))
	}
	rec, err := RecordExec(parent, func() (Result, error) { return Result{}, nil })
	must(t, err)
	if files, err := os.ReadDir(logDir); err != nil || len(files) != 1000 {
		t.Fatalf("logs=%d, %v", len(files), err)
	}
	if _, err := os.Stat(filepath.Join(logDir, fmt.Sprintf("%024x.json", 0))); !os.IsNotExist(err) {
		t.Fatal("oldest log retained", err)
	}
	_, err = ExecutionLogs(parent, Request{Op: OpLog, Path: rec.ExecutionID})
	must(t, err)
}

func TestStageImportLimitsAndManifestValidation(t *testing.T) {
	source, work := t.TempDir(), t.TempDir()
	must(t, os.WriteFile(filepath.Join(source, "incoming"), bytes.Repeat([]byte("a"), 1<<15), 0644))
	must(t, os.WriteFile(filepath.Join(work, "current"), []byte("saved"), 0644))
	var archive bytes.Buffer
	must(t, filetree.Pack(&archive, source, StageFormat))
	for _, limit := range []int64{int64(archive.Len() - 1), int64(archive.Len() + 1), 1 << 20} {
		h := StageHandler{MaxBytes: limit, Import: func(_ context.Context, r io.Reader, n int64) error { return ReplaceStageLimited(work, r, n) }}
		req := httptest.NewRequest(http.MethodPut, StagePath, bytes.NewReader(archive.Bytes()))
		req.ContentLength = -1
		reply := httptest.NewRecorder()
		h.ServeHTTP(reply, req)
		if limit < 1<<20 {
			if reply.Code != 413 {
				t.Fatalf("limit %d: %d", limit, reply.Code)
			}
			if data, err := os.ReadFile(filepath.Join(work, "current")); err != nil || string(data) != "saved" {
				t.Fatal(data, err)
			}
		} else if reply.Code != 204 {
			t.Fatal(reply.Code, reply.Body)
		}
	}
	if err := (filetree.Manifest{{Path: "link", Kind: "link", Target: "dest"}, {Path: "link/file", Kind: "dir"}}).Validate(100); err == nil {
		t.Fatal("accepted non-directory parent")
	}
	b, _ := json.Marshal(filetree.Manifest{{Path: "big", Kind: "file", Size: 101, Digest: strings.Repeat("a", 64)}})
	if _, err := filetree.ReadManifest(bytes.NewReader(b), 100); err != filetree.ErrArchiveLimit {
		t.Fatal(err)
	}
	for _, m := range []filetree.Manifest{make(filetree.Manifest, filetree.MaxArchiveEntries+1), {{Path: strings.Repeat("d", 4096), Kind: "dir"}}} {
		if err := m.Validate(0); !errors.Is(err, filetree.ErrArchiveLimit) {
			t.Fatal(err)
		}
	}
	if _, err := filetree.ReadManifest(strings.NewReader("["+strings.Repeat("{},", filetree.MaxArchiveEntries)+"{}]"), 0); !errors.Is(err, filetree.ErrArchiveLimit) {
		t.Fatal(err)
	}
}

type countBody struct {
	io.ReadCloser
	bytes *atomic.Int64
}

func (c *countBody) Read(b []byte) (int, error) { n, e := c.ReadCloser.Read(b); c.bytes.Add(int64(n)); return n, e }

type countReply struct {
	http.ResponseWriter
	bytes *atomic.Int64
}

func (c *countReply) Write(p []byte) (int, error) { n, e := c.ResponseWriter.Write(p); c.bytes.Add(int64(n)); return n, e }

func TestStageStreamsAndForwarder(t *testing.T) {
	first := make(chan struct{})
	srv := httptest.NewServer(StageHandler{Run: func(ctx context.Context, _ StageCommand, stdout, stderr io.Writer) (int, error) {
		if _, err := io.WriteString(stdout, "first"); err != nil {
			return -1, err
		}
		select {
		case <-first:
		case <-ctx.Done():
			return -1, ctx.Err()
		}
		_, err := io.WriteString(stderr, "last")
		return 17, err
	}})
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	delivered := make(chan error, 1)
	go func() {
		b := make([]byte, len("first"))
		_, err := io.ReadFull(r, b)
		if string(b) != "first" && err == nil {
			err = errors.New("unexpected first log")
		}
		delivered <- err
		close(first)
	}()
	var stderr strings.Builder
	code, err := (StageClient{HTTP: srv.Client(), URL: srv.URL}).Run(ctx, StageCommand{Args: []string{"test"}}, "", w, &stderr)
	if err != nil || code != 17 || stderr.String() != "last" || <-delivered != nil {
		t.Fatalf("code=%d stderr=%q err=%v", code, stderr.String(), err)
	}

	worker := httptest.NewServer(StageHandler{Run: func(_ context.Context, c StageCommand, out, _ io.Writer) (int, error) {
		_, err := io.Copy(out, c.Stdin)
		return 8, err
	}})
	defer worker.Close()
	proxy := httptest.NewServer(http.HandlerFunc((StageClient{HTTP: worker.Client(), URL: worker.URL}).Forward))
	defer proxy.Close()
	var out bytes.Buffer
	code, err = (StageClient{HTTP: proxy.Client(), URL: proxy.URL}).Run(t.Context(), StageCommand{Args: []string{"cat"}, Stdin: strings.NewReader("input via supervisor")}, "", &out, io.Discard)
	if err != nil || code != 8 || out.String() != "input via supervisor" {
		t.Fatal(code, out.String(), err)
	}
}

func TestStageDeltaAndFallbacks(t *testing.T) {
	work := t.TempDir()
	const limit = 16 << 20
	random := make([]byte, 1<<20)
	_, err := rand.Read(random)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(work, "dependency"), random, 0644))
	must(t, os.Mkdir(filepath.Join(work, "node_modules"), 0755))
	must(t, os.WriteFile(filepath.Join(work, "node_modules", "x"), []byte("cached"), 0644))
	must(t, os.Symlink("dependency", filepath.Join(work, "link")))
	cacheA, cacheB := filetree.BlobStore(t.TempDir()), filetree.BlobStore(t.TempDir())
	for i, cache := range []filetree.BlobStore{cacheA, cacheA, cacheB} {
		dir := t.TempDir()
		var puts, gets atomic.Int64
		stage := StageHandler{
			MaxBytes: limit,
			Import:   func(_ context.Context, r io.Reader, n int64) error { return ReplaceStageLimited(dir, r, n) },
			Export:   func(_ context.Context, w io.Writer) error { return filetree.Pack(w, dir, StageFormat) },
			Run: func(_ context.Context, _ StageCommand, stdout, _ io.Writer) (int, error) {
				if b, e := os.ReadFile(filepath.Join(dir, "link")); e != nil || !bytes.Equal(b, random) {
					t.Error("incomplete stage input", e)
				}
				if _, e := os.Stat(filepath.Join(dir, "node_modules", "x")); e != nil {
					t.Error(e)
				}
				_, _ = io.WriteString(stdout, "building")
				return 17, os.WriteFile(filepath.Join(dir, "executable"), []byte("build"), 0755)
			},
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if act := r.Header.Get(StageSyncHeader); act != "" {
				if act == "apply" {
					r.Body = &countBody{r.Body, &puts}
				} else if act == "download" {
					w = &countReply{w, &gets}
				}
				if i == 1 {
					ServeStageDelta(w, r, cache, limit, dir, nil)
				} else {
					ServeStageDelta(w, r, cache, limit, "", stage)
				}
			} else {
				stage.ServeHTTP(w, r)
			}
		}))
		var out strings.Builder
		code, err := (StageClient{HTTP: srv.Client(), URL: srv.URL, Delta: true}).Run(t.Context(), StageCommand{Args: []string{"build"}, WorkingDir: "/workspace"}, work, &out, io.Discard)
		srv.Close()
		if err != nil || code != 17 || out.String() != "building" {
			t.Fatalf("stage %d: %d %s %v", i, code, out.String(), err)
		}
		if i == 1 && puts.Load() > 10000 || i != 1 && puts.Load() < 1<<20 || gets.Load() > 10000 {
			t.Fatalf("delta bytes at %d: upload=%d download=%d", i, puts.Load(), gets.Load())
		}
		if info, err := os.Stat(filepath.Join(work, "executable")); err != nil || info.Mode().Perm() != 0755 {
			t.Fatal(info, err)
		}
	}

	// Legacy worker fallback
	dir, ws := t.TempDir(), t.TempDir()
	must(t, os.WriteFile(filepath.Join(ws, "a"), []byte("input"), 0600))
	var methods []string
	legacy := StageHandler{
		Import: func(_ context.Context, r io.Reader, _ int64) error { return ReplaceStage(dir, r) },
		Export: func(_ context.Context, w io.Writer) error { return filetree.Pack(w, dir, StageFormat) },
		Run:    func(context.Context, StageCommand, io.Writer, io.Writer) (int, error) { return 0, nil },
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		legacy.ServeHTTP(w, r)
	}))
	defer srv.Close()
	if _, err := (StageClient{HTTP: srv.Client(), URL: srv.URL, Delta: true}).Run(t.Context(), StageCommand{Args: []string{"true"}, WorkingDir: Workspace}, ws, nil, nil); err != nil || !slices.Equal(methods, []string{"OPTIONS", "PUT", "POST", "GET"}) {
		t.Fatal(methods, err)
	}

	// Cache conflict fallback
	work2, remote := t.TempDir(), t.TempDir()
	var attempts, runs atomic.Int32
	stage2 := StageHandler{
		MaxBytes: 1 << 20,
		Import:   func(_ context.Context, r io.Reader, n int64) error { return ReplaceStageLimited(remote, r, n) },
		Export:   func(_ context.Context, w io.Writer) error { return filetree.Pack(w, remote, StageFormat) },
		Run:      func(context.Context, StageCommand, io.Writer, io.Writer) (int, error) { runs.Add(1); return 0, nil },
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get(StageSyncHeader) {
		case stageSyncVersion:
			w.Header().Set(StageSyncHeader, stageSyncVersion)
			w.WriteHeader(http.StatusNoContent)
		case "offer":
			_, _ = io.WriteString(w, "[]")
		case "apply":
			attempts.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusConflict)
		default:
			stage2.ServeHTTP(w, r)
		}
	}))
	defer srv2.Close()
	if code, err := (StageClient{HTTP: srv2.Client(), URL: srv2.URL, Delta: true}).Run(t.Context(), StageCommand{Args: []string{"build"}, WorkingDir: "/workspace"}, work2, io.Discard, io.Discard); err != nil || code != 0 || attempts.Load() != 2 || runs.Load() != 1 {
		t.Fatalf("conflict fallback: code=%d attempts=%d runs=%d err=%v", code, attempts.Load(), runs.Load(), err)
	}

	// Capacity fallback on each delta phase
	for _, action := range []string{stageSyncVersion, "offer", "apply", "download"} {
		t.Run("fallback-"+action, func(t *testing.T) {
			wDir, rDir := t.TempDir(), t.TempDir()
			store := filetree.BlobStore(t.TempDir())
			var runs, gets atomic.Int32
			st := StageHandler{
				MaxBytes: 1 << 20,
				Import:   func(_ context.Context, r io.Reader, n int64) error { return ReplaceStageLimited(rDir, r, n) },
				Export:   func(_ context.Context, w io.Writer) error { gets.Add(1); return filetree.Pack(w, rDir, StageFormat) },
				Run: func(context.Context, StageCommand, io.Writer, io.Writer) (int, error) {
					runs.Add(1)
					return 0, os.WriteFile(filepath.Join(rDir, "artifact"), []byte("result"), 0600)
				},
			}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Header.Get(StageSyncHeader) {
				case action:
					w.Header().Set(StageSyncHeader, "full")
					w.WriteHeader(http.StatusUnprocessableEntity)
				case "":
					st.ServeHTTP(w, r)
				default:
					ServeStageDelta(w, r, store, 1<<20, rDir, nil)
				}
			}))
			defer s.Close()
			code, err := (StageClient{HTTP: s.Client(), URL: s.URL, Delta: true, MaxBytes: 1 << 20}).Run(t.Context(), StageCommand{Args: []string{"build"}, WorkingDir: Workspace}, wDir, io.Discard, io.Discard)
			data, readErr := os.ReadFile(filepath.Join(wDir, "artifact"))
			if err != nil || code != 0 || readErr != nil || string(data) != "result" || runs.Load() != 1 || gets.Load() != 1 {
				t.Fatalf("code=%d runs=%d gets=%d artifact=%q err=%v/%v", code, runs.Load(), gets.Load(), data, err, readErr)
			}
		})
	}
}
