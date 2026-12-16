package lazylayer

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/containerd/stargz-snapshotter/estargz"
)

type memRangeTransport struct {
	mu   sync.Mutex
	data []byte
}

func (m *memRangeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	rng := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
	loS, hiS, ok := strings.Cut(rng, "-")
	if !ok {
		return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader("bad range"))}, nil
	}
	lo, _ := strconv.ParseInt(loS, 10, 64)
	hi, _ := strconv.ParseInt(hiS, 10, 64)
	m.mu.Lock()
	chunk := append([]byte(nil), m.data[lo:hi+1]...)
	size := int64(len(m.data))
	m.mu.Unlock()
	hdr := make(http.Header)
	hdr.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", lo, hi, size))
	hdr.Set("Content-Length", strconv.Itoa(len(chunk)))
	return &http.Response{
		StatusCode:    206,
		Header:        hdr,
		ContentLength: int64(len(chunk)),
		Body:          io.NopCloser(bytes.NewReader(chunk)),
	}, nil
}

func buildTestEstargz(t *testing.T, content string) ([]byte, string) {
	t.Helper()
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	if err := tw.WriteHeader(&tar.Header{Name: "hello.txt", Mode: 0644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	rc, err := estargz.Build(io.NewSectionReader(bytes.NewReader(tarBuf.Bytes()), 0, int64(tarBuf.Len())), estargz.WithChunkSize(1024))
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	blob, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return blob, rc.TOCDigest().String()
}

func TestLazyLayerVerifyCacheAndDetachedContext(t *testing.T) {
	want := strings.Repeat("basalt-estargz-chunk-", 120)
	blob, toc := buildTestEstargz(t, want)
	tr := &memRangeTransport{data: blob}
	hc := &http.Client{Transport: tr}

	// Open with a short-lived context, then cancel it before reading file chunks.
	openCtx, cancel := context.WithCancel(t.Context())
	layer, err := Open(openCtx, hc, "http://example.invalid/blob", int64(len(blob)), toc, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()
	cancel()

	f, err := layer.Open("hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, len(want))
	n, err := f.ReadAt(buf, 0)
	if err != nil && err != io.EOF {
		t.Fatalf("first read after openCtx cancel failed: %v", err)
	}
	if string(buf[:n]) != want {
		t.Fatalf("content mismatch: got %d bytes", n)
	}
	reqsAfterFirst := layer.Counts.Requests.Load()

	// Second read must hit cache without making new HTTP requests.
	buf2 := make([]byte, 64)
	if n2, err := f.ReadAt(buf2, 10); err != nil || string(buf2[:n2]) != want[10:74] {
		t.Fatalf("cached read failed: n=%d err=%v", n2, err)
	}
	if got := layer.Counts.Requests.Load(); got != reqsAfterFirst {
		t.Fatalf("expected zero new requests on cached read, got %d -> %d", reqsAfterFirst, got)
	}

	// Bad TOC must fail closed.
	if _, err := Open(t.Context(), hc, "http://example.invalid/blob", int64(len(blob)), "sha256:"+strings.Repeat("0", 64), t.TempDir()); err == nil {
		t.Fatal("expected tampered TOC digest to fail")
	}

	// Tampered chunk bytes must fail closed.
	entry, ok := layer.reader.ChunkEntryForOffset("hello.txt", 0)
	if !ok {
		t.Fatal("missing chunk entry")
	}
	badBlob := append([]byte(nil), blob...)
	badBlob[entry.Offset+entry.ChunkSize/2] ^= 0xff
	badHC := &http.Client{Transport: &memRangeTransport{data: badBlob}}
	badLayer, err := Open(t.Context(), badHC, "http://example.invalid/blob", int64(len(badBlob)), toc, t.TempDir())
	if err == nil {
		defer badLayer.Close()
		bf, err := badLayer.Open("hello.txt")
		if err != nil {
			t.Fatal(err)
		}
		defer bf.Close()
		if _, err := bf.ReadAt(make([]byte, 64), 0); err == nil {
			t.Fatal("expected tampered chunk to fail SHA-256 verification")
		}
	}
}
