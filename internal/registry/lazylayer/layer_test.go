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
	loS, hiS, ok := strings.Cut(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-")
	if !ok {
		return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader("bad range"))}, nil
	}
	lo, _ := strconv.ParseInt(loS, 10, 64)
	hi, _ := strconv.ParseInt(hiS, 10, 64)
	m.mu.Lock()
	chunk, size := append([]byte(nil), m.data[lo:hi+1]...), int64(len(m.data))
	m.mu.Unlock()
	return &http.Response{
		StatusCode:    206,
		Header:        http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", lo, hi, size)}, "Content-Length": {strconv.Itoa(len(chunk))}},
		ContentLength: int64(len(chunk)),
		Body:          io.NopCloser(bytes.NewReader(chunk)),
	}, nil
}

func TestLazyLayerVerifyCacheAndDetachedContext(t *testing.T) {
	want := strings.Repeat("basalt-estargz-chunk-", 120)
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	_ = tw.WriteHeader(&tar.Header{Name: "hello.txt", Mode: 0644, Size: int64(len(want)), Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte(want))
	_ = tw.Close()
	rc, err := estargz.Build(io.NewSectionReader(bytes.NewReader(tarBuf.Bytes()), 0, int64(tarBuf.Len())), estargz.WithChunkSize(1024))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	toc := rc.TOCDigest().String()
	hc := &http.Client{Transport: &memRangeTransport{data: blob}}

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
	if n, err := f.ReadAt(buf, 0); (err != nil && err != io.EOF) || string(buf[:n]) != want {
		t.Fatalf("first read: n=%d err=%v", n, err)
	}
	reqsAfterFirst := layer.Counts.Requests.Load()
	buf2 := make([]byte, 64)
	if n2, err := f.ReadAt(buf2, 10); err != nil || string(buf2[:n2]) != want[10:74] || layer.Counts.Requests.Load() != reqsAfterFirst {
		t.Fatalf("cached read: n=%d err=%v reqs=%d->%d", n2, err, reqsAfterFirst, layer.Counts.Requests.Load())
	}
	if _, err := Open(t.Context(), hc, "http://example.invalid/blob", int64(len(blob)), "sha256:"+strings.Repeat("0", 64), t.TempDir()); err == nil {
		t.Fatal("expected tampered TOC digest to fail")
	}
	entry, ok := layer.reader.ChunkEntryForOffset("hello.txt", 0)
	if !ok {
		t.Fatal("missing chunk entry")
	}
	badBlob := append([]byte(nil), blob...)
	badBlob[entry.Offset+entry.ChunkSize/2] ^= 0xff
	if badLayer, err := Open(t.Context(), &http.Client{Transport: &memRangeTransport{data: badBlob}}, "http://example.invalid/blob", int64(len(badBlob)), toc, t.TempDir()); err == nil {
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
