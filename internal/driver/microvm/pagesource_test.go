package microvm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hejw/basalt/internal/snapshot"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func check[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T { t.Helper(); must(t, err); return v }
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func shaHex(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func TestPCIDeviceAndConfidentialValidation(t *testing.T) {
	must(t, (PCIDevice{BDF: "0000:65:00.0", IOMMUGroup: 12}).Validate())
	for _, bad := range []PCIDevice{{BDF: ""}, {BDF: "65:00.0"}, {BDF: "0000:65:00.8"}, {BDF: "0000:65:00.0", IOMMUGroup: -1}} {
		if bad.Validate() == nil {
			t.Fatalf("expected error for %+v", bad)
		}
	}
	must(t, (ConfidentialConfig{Kind: TEESEVSNP, AttestationURL: "https://attest.internal", InitDataSHA256: strings.Repeat("a", 64)}).Validate())
	must(t, (ConfidentialConfig{Kind: TEETDX}).Validate())
	for _, bad := range []ConfidentialConfig{{Kind: "sgx"}, {Kind: TEESEVSNP, AttestationURL: "http://insecure.local"}, {Kind: TEETDX, InitDataSHA256: "not-a-digest"}} {
		if bad.Validate() == nil {
			t.Fatalf("expected error for %+v", bad)
		}
	}
}

func TestTieredChunkPageSourceL1L2L3AndSingleflight(t *testing.T) {
	dir := t.TempDir()
	l3 := snapshot.DirChunkStore{Root: filepath.Join(dir, "l3")}
	const cs int64 = 4096
	c0, c2 := bytes.Repeat([]byte{0x11}, int(cs)), bytes.Repeat([]byte{0x33}, int(cs))
	h0, h2 := shaHex(c0), shaHex(c2)
	must(t, l3.PutChunk(context.Background(), h2, c2))
	var peerCalls atomic.Int64
	peerClient := &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		peerCalls.Add(1)
		if strings.HasSuffix(req.URL.Path, "/"+h0) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(c0)), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})}
	src := check(NewTieredChunkPageSource(snapshot.ChunkManifest{
		Version: 1, CheckpointID: "cp-1", ChunkSize: cs, MemorySize: cs * 3, MemoryChunks: []string{h0, "", h2},
	}, filepath.Join(dir, "l1"), []string{"https://peer1.internal"}, peerClient, l3))(t)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			buf := make([]byte, 128)
			if _, err := src.ReadAt(buf, 64); err != nil || !bytes.Equal(buf, bytes.Repeat([]byte{0x11}, 128)) {
				t.Errorf("ReadAt chunk0: %v", err)
			}
		})
	}
	wg.Wait()
	if src.L2Hits.Load() != 1 {
		t.Fatalf("expected 1 L2 hit, got %d", src.L2Hits.Load())
	}
	check(src.ReadAt(make([]byte, 64), 0))(t)
	if src.L1Hits.Load() < 1 {
		t.Fatal("expected L1 hit after L2 promotion")
	}
	zbuf := bytes.Repeat([]byte{0xff}, 256)
	check(src.ReadAt(zbuf, cs))(t)
	if !bytes.Equal(zbuf, make([]byte, 256)) || src.ZeroHits.Load() != 1 {
		t.Fatal("expected zero-filled sparse chunk hit")
	}
	src.PrefetchChunks(context.Background(), []uint32{2})
	if src.L3Hits.Load() != 1 {
		t.Fatalf("expected 1 L3 hit on prefetch, got %d", src.L3Hits.Load())
	}
	buf2 := make([]byte, 64)
	check(src.ReadAt(buf2, cs*2+10))(t)
	if !bytes.Equal(buf2, bytes.Repeat([]byte{0x33}, 64)) {
		t.Fatal("unexpected chunk2 data")
	}
}
