package rpc

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/core/filetree"
)

func TestStageImportLimitsAndAtomicReplacement(t *testing.T) {
	source, work := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "incoming"), bytes.Repeat([]byte("a"), 1<<15), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "current"), []byte("saved"), 0644); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := filetree.Pack(&archive, source, StageFormat); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int64{int64(archive.Len() - 1), int64(archive.Len() + 1), 1 << 20} {
		h := StageHandler{MaxBytes: limit, Import: func(_ context.Context, r io.Reader, n int64) error { return ReplaceStageLimited(work, r, n) }}
		req := httptest.NewRequest(http.MethodPut, StagePath, bytes.NewReader(archive.Bytes()))
		req.ContentLength = -1
		reply := httptest.NewRecorder()
		h.ServeHTTP(reply, req)
		if limit < 1<<20 {
			if reply.Code != 413 {
				t.Fatalf("limit %d: %d %s", limit, reply.Code, reply.Body)
			}
			if data, err := os.ReadFile(filepath.Join(work, "current")); err != nil || string(data) != "saved" {
				t.Fatal(data, err)
			}
		} else if reply.Code != 204 {
			t.Fatal(reply.Code, reply.Body)
		}
	}
}

func TestStageStdinThroughForwarder(t *testing.T) {
	h := StageHandler{Run: func(_ context.Context, c StageCommand, out, stderr io.Writer) (int, error) {
		_, err := io.Copy(out, c.Stdin)
		return 8, err
	}}
	worker := httptest.NewServer(h)
	defer worker.Close()
	proxy := httptest.NewServer(http.HandlerFunc((StageClient{HTTP: worker.Client(), URL: worker.URL}).Forward))
	defer proxy.Close()
	var out bytes.Buffer
	code, err := (StageClient{HTTP: proxy.Client(), URL: proxy.URL}).Run(t.Context(), StageCommand{Args: []string{"cat"}, Stdin: strings.NewReader("input via supervisor")}, "", &out, io.Discard)
	if err != nil || code != 8 || out.String() != "input via supervisor" {
		t.Fatal(code, out.String(), err)
	}
}
