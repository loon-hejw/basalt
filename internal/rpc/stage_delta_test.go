package rpc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hejw/basalt/internal/core/filetree"
)

func TestStageDeltaAcrossTasksAndNodes(t *testing.T) {
	work := t.TempDir()
	const limit = 16 << 20
	random := make([]byte, 1<<20)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "dependency"), random, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(work, "node_modules"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "node_modules", "x"), []byte("cached"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dependency", filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	cacheA := filetree.BlobStore(t.TempDir())
	cacheB := filetree.BlobStore(t.TempDir())
	for i, cache := range []filetree.BlobStore{cacheA, cacheA, cacheB} {
		dir := t.TempDir()
		var puts, gets atomic.Int64
		stage := StageHandler{MaxBytes: limit,
			Import: func(ctx context.Context, r io.Reader, n int64) error { return ReplaceStageLimited(dir, r, n) },
			Export: func(ctx context.Context, w io.Writer) error { return filetree.Pack(w, dir, StageFormat) },
			Run: func(ctx context.Context, c StageCommand, stdout, stderr io.Writer) (int, error) {
				b, e := os.ReadFile(filepath.Join(dir, "link"))
				if e != nil || !bytes.Equal(b, random) {
					t.Error("incomplete stage input", e)
				}
				if _, e = os.Stat(filepath.Join(dir, "node_modules", "x")); e != nil {
					t.Error(e)
				}
				_, _ = io.WriteString(stdout, "building")
				return 17, os.WriteFile(filepath.Join(dir, "executable"), []byte("build"), 0755)
			},
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(StageSyncHeader) != "" {
				if r.Header.Get(StageSyncHeader) == "apply" {
					r.Body = &countBody{r.Body, &puts}
				}
				if r.Header.Get(StageSyncHeader) == "download" {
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
		c := StageClient{HTTP: srv.Client(), URL: srv.URL, Delta: true}
		var out strings.Builder
		code, err := c.Run(t.Context(), StageCommand{Args: []string{"build"}, WorkingDir: "/workspace"}, work, &out, io.Discard)
		srv.Close()
		if err != nil || code != 17 || out.String() != "building" {
			t.Fatalf("stage %d: %d %s %v", i, code, out.String(), err)
		}
		if i == 1 && puts.Load() > 10000 || i != 1 && puts.Load() < 1<<20 || gets.Load() > 10000 {
			t.Fatalf("unexpected delta bytes at %d upload=%d download=%d", i, puts.Load(), gets.Load())
		}
		info, err := os.Stat(filepath.Join(work, "executable"))
		if err != nil || info.Mode().Perm() != 0755 {
			t.Fatal(info, err)
		}
		t.Logf("stage %d upload %d bytes, download %d bytes", i, puts.Load(), gets.Load())
	}
}

type countBody struct {
	io.ReadCloser
	bytes *atomic.Int64
}

func (c *countBody) Read(b []byte) (int, error) {
	n, e := c.ReadCloser.Read(b)
	c.bytes.Add(int64(n))
	return n, e
}

type countReply struct {
	http.ResponseWriter
	bytes *atomic.Int64
}

func (c *countReply) Write(p []byte) (int, error) {
	n, e := c.ResponseWriter.Write(p)
	c.bytes.Add(int64(n))
	return n, e
}

func TestDeltaFallsBackForLegacyWorker(t *testing.T) {
	dir, ws := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a"), []byte("input"), 0600); err != nil {
		t.Fatal(err)
	}
	var methods []string
	stage := StageHandler{Import: func(_ context.Context, r io.Reader, _ int64) error { return ReplaceStage(dir, r) }, Export: func(_ context.Context, w io.Writer) error { return filetree.Pack(w, dir, StageFormat) }, Run: func(context.Context, StageCommand, io.Writer, io.Writer) (int, error) { return 0, nil }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		stage.ServeHTTP(w, r)
	}))
	defer srv.Close()
	_, err := (StageClient{HTTP: srv.Client(), URL: srv.URL, Delta: true}).Run(t.Context(), StageCommand{Args: []string{"true"}, WorkingDir: Workspace}, ws, nil, nil)
	if err != nil || !slices.Equal(methods, []string{"OPTIONS", "PUT", "POST", "GET"}) {
		t.Fatal(methods, err)
	}
}

func TestStageCacheChangesBeforeExecFallBackWithoutReplaying(t *testing.T) {
	work, remote := t.TempDir(), t.TempDir()
	var attempts, runs atomic.Int32
	stage := StageHandler{MaxBytes: 1 << 20,
		Import: func(ctx context.Context, r io.Reader, n int64) error { return ReplaceStageLimited(remote, r, n) },
		Export: func(ctx context.Context, w io.Writer) error { return filetree.Pack(w, remote, StageFormat) },
		Run: func(ctx context.Context, c StageCommand, stdout, stderr io.Writer) (int, error) {
			runs.Add(1)
			return 0, nil
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get(StageSyncHeader) {
		case stageSyncVersion:
			w.Header().Set(StageSyncHeader, stageSyncVersion)
			w.WriteHeader(http.StatusNoContent)
		case "offer":
			io.WriteString(w, "[]")
		case "apply":
			attempts.Add(1)
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusConflict)
		default:
			stage.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()
	c := StageClient{HTTP: srv.Client(), URL: srv.URL, Delta: true}
	code, err := c.Run(t.Context(), StageCommand{Args: []string{"build"}, WorkingDir: "/workspace"}, work, io.Discard, io.Discard)
	if err != nil || code != 0 || attempts.Load() != 2 || runs.Load() != 1 {
		t.Fatalf("run=%d attempts=%d executions=%d err=%v", code, attempts.Load(), runs.Load(), err)
	}
}

func TestManifestRejectsDescendantOfLinkAndOverBudget(t *testing.T) {
	m := filetree.Manifest{{Path: "link", Kind: "link", Target: "dest"}, {Path: "link/file", Kind: "dir"}}
	if err := m.Validate(100); err == nil {
		t.Fatal("accepted non-directory parent")
	}
	m = filetree.Manifest{{Path: "big", Kind: "file", Size: 101, Digest: strings.Repeat("a", 64)}}
	b, _ := json.Marshal(m)
	if _, err := filetree.ReadManifest(bytes.NewReader(b), 100); err != filetree.ErrArchiveLimit {
		t.Fatal(err)
	}
}

func TestStageCapacityFallbackRunsOnce(t *testing.T) {
	for _, action := range []string{stageSyncVersion, "offer", "apply", "download"} {
		t.Run(action, func(t *testing.T) {
			work, remote := t.TempDir(), t.TempDir()
			store := filetree.BlobStore(t.TempDir())
			const limit = 1 << 20
			var runs, gets atomic.Int32
			stage := StageHandler{MaxBytes: limit,
				Import: func(ctx context.Context, r io.Reader, n int64) error { return ReplaceStageLimited(remote, r, n) },
				Export: func(ctx context.Context, w io.Writer) error {
					gets.Add(1)
					return filetree.Pack(w, remote, StageFormat)
				},
				Run: func(ctx context.Context, c StageCommand, stdout, stderr io.Writer) (int, error) {
					runs.Add(1)
					return 0, os.WriteFile(filepath.Join(remote, "artifact"), []byte("result"), 0600)
				},
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Header.Get(StageSyncHeader) {
				case action:
					w.Header().Set(StageSyncHeader, "full")
					w.WriteHeader(http.StatusUnprocessableEntity)
				case "":
					stage.ServeHTTP(w, r)
				default:
					ServeStageDelta(w, r, store, limit, remote, nil)
				}
			}))
			defer srv.Close()
			client := StageClient{HTTP: srv.Client(), URL: srv.URL, Delta: true, MaxBytes: limit}
			code, err := client.Run(t.Context(), StageCommand{Args: []string{"build"}, WorkingDir: Workspace}, work, io.Discard, io.Discard)
			data, readErr := os.ReadFile(filepath.Join(work, "artifact"))
			if err != nil || code != 0 || readErr != nil || string(data) != "result" || runs.Load() != 1 || gets.Load() != 1 {
				t.Fatalf("code=%d runs=%d exports=%d artifact=%q: %v, %v", code, runs.Load(), gets.Load(), data, err, readErr)
			}
		})
	}
}

func TestManifestPathAndEntryLimits(t *testing.T) {
	tooMany := make(filetree.Manifest, filetree.MaxArchiveEntries+1)
	long := filetree.Manifest{{Path: strings.Repeat("d", 4096), Kind: "dir"}}
	for _, m := range []filetree.Manifest{tooMany, long} {
		if err := m.Validate(0); !errors.Is(err, filetree.ErrArchiveLimit) {
			t.Fatal(err)
		}
	}
	raw := "[" + strings.Repeat("{},", filetree.MaxArchiveEntries) + "{}]"
	if _, err := filetree.ReadManifest(strings.NewReader(raw), 0); !errors.Is(err, filetree.ErrArchiveLimit) {
		t.Fatal(err)
	}
}
