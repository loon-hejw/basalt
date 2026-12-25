package snapshot

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type countingChunkStore struct {
	ChunkBackend
	puts atomic.Int64
}

func (c *countingChunkStore) PutChunk(ctx context.Context, sha string, data []byte) error {
	c.puts.Add(1)
	return c.ChunkBackend.PutChunk(ctx, sha, data)
}

func TestChunkStoreSparseDedupAndReconstruct(t *testing.T) {
	dir := t.TempDir()
	base := DirChunkStore{Root: filepath.Join(dir, "cas")}
	counted := &countingChunkStore{ChunkBackend: base}
	const chunkSize int64 = 4096
	chunkA := bytes.Repeat([]byte("A"), int(chunkSize))
	srcData := append(append(append(append([]byte{}, chunkA...), make([]byte, chunkSize)...), chunkA...), "tail-bytes-12345"...)
	srcPath := filepath.Join(dir, "memory.bin")
	if err := os.WriteFile(srcPath, srcData, 0600); err != nil {
		t.Fatal(err)
	}
	total, hashes, err := SplitFileToChunks(t.Context(), counted, srcPath, chunkSize)
	if err != nil || total != int64(len(srcData)) || len(hashes) != 4 || hashes[1] != "" || hashes[0] != hashes[2] || counted.puts.Load() != 2 {
		t.Fatalf("split: total=%d hashes=%v puts=%d err=%v", total, hashes, counted.puts.Load(), err)
	}
	manifest := ChunkManifest{Version: 1, CheckpointID: "cp-test-1", Arch: "arm64", ChunkSize: chunkSize, MemorySize: total, MemoryChunks: hashes, StateSHA256: hashBytes([]byte("vmstate"))}
	if err := base.PutManifest(t.Context(), manifest.CheckpointID, manifest); err != nil {
		t.Fatal(err)
	}
	gotManifest, err := base.GetManifest(t.Context(), manifest.CheckpointID)
	if err != nil || gotManifest.CheckpointID != manifest.CheckpointID || len(gotManifest.MemoryChunks) != 4 {
		t.Fatalf("manifest round-trip: %+v err=%v", gotManifest, err)
	}
	dstPath := filepath.Join(dir, "reconstructed.bin")
	if err := ReconstructFile(t.Context(), base, gotManifest.MemoryChunks, gotManifest.ChunkSize, gotManifest.MemorySize, dstPath); err != nil {
		t.Fatal(err)
	}
	if gotData, err := os.ReadFile(dstPath); err != nil || !bytes.Equal(gotData, srcData) {
		t.Fatalf("reconstructed mismatch: err=%v", err)
	}
	corruptPath, _ := base.chunkPath(hashes[0])
	_ = os.Chmod(corruptPath, 0600)
	_ = os.WriteFile(corruptPath, bytes.Repeat([]byte("X"), int(chunkSize)), 0600)
	if _, err := base.GetChunk(t.Context(), hashes[0]); err == nil {
		t.Fatal("expected corrupt chunk digest error")
	}
}

func TestNamespaceReusesS3ClientAndDefaultCredentials(t *testing.T) {
	temp := t.TempDir()
	creds := filepath.Join(temp, "credentials")
	if err := os.WriteFile(creds, []byte("[fixture]\naws_access_key_id = LOCALFIXTURE\naws_secret_access_key = fixture-only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN"} {
		t.Setenv(key, "")
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", creds)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(temp, "config"))
	t.Setenv("AWS_PROFILE", "fixture")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=LOCALFIXTURE/") || r.URL.Path != "/tasks/session/HEAD" {
			t.Errorf("unexpected request for %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	b, err := (Profile{Endpoint: srv.URL, Region: "us-east-1", Bucket: "tasks"}).Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := b.Under("session")
	if err != nil || scoped.(s3Store).client != b.(s3Store).client {
		t.Fatalf("namespace: err=%v", err)
	}
	if h, err := scoped.Head(t.Context()); err != nil || h.Revision != "" {
		t.Fatalf("empty HEAD: %+v %v", h, err)
	}
}
