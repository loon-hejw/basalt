package snapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const DefaultChunkSize int64 = 2 << 20

type ChunkManifest struct {
	Version        int      `json:"version"`
	CheckpointID   string   `json:"checkpoint_id"`
	Arch           string   `json:"arch"`
	CPUFingerprint string   `json:"cpu_fingerprint,omitempty"`
	KernelSHA256   string   `json:"kernel_sha256,omitempty"`
	FirecrackerSHA string   `json:"firecracker_sha256,omitempty"`
	ChunkSize      int64    `json:"chunk_size"`
	MemorySize     int64    `json:"memory_size"`
	MemoryChunks   []string `json:"memory_chunks"`
	RootSize       int64    `json:"root_size"`
	RootChunks     []string `json:"root_chunks"`
	StateSHA256    string   `json:"state_sha256"`
	HotPagesSHA256 string   `json:"hotpages_sha256,omitempty"`
}

type ChunkBackend interface {
	PutChunk(ctx context.Context, sha string, data []byte) error
	GetChunk(ctx context.Context, sha string) ([]byte, error)
	HasChunk(ctx context.Context, sha string) (bool, error)
	PutManifest(ctx context.Context, cpID string, m ChunkManifest) error
	GetManifest(ctx context.Context, cpID string) (ChunkManifest, error)
}

func ValidChunkHash(sha string) bool {
	if len(sha) != 64 {
		return false
	}
	for i := range len(sha) {
		if c := sha[i]; !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func hashBytes(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }

type rawStore interface {
	has(ctx context.Context, key string) (bool, error)
	put(ctx context.Context, key string, data []byte, mode os.FileMode) error
	get(ctx context.Context, key string) ([]byte, error)
}

func chunkRelKey(sha string) (string, error) {
	if !ValidChunkHash(sha) {
		return "", fmt.Errorf("invalid chunk hash %q", sha)
	}
	return path.Join("chunks", sha[:2], sha), nil
}

func manifestRelKey(cpID string) (string, error) {
	if cpID == "" || strings.ContainsAny(cpID, "/\\\x00..") {
		return "", fmt.Errorf("invalid checkpoint id %q", cpID)
	}
	return path.Join("manifests", cpID+".json"), nil
}

func hasChunk(ctx context.Context, s rawStore, sha string) (bool, error) {
	key, err := chunkRelKey(sha)
	if err != nil {
		return false, err
	}
	return s.has(ctx, key)
}

func putChunk(ctx context.Context, s rawStore, sha string, data []byte) error {
	key, err := chunkRelKey(sha)
	if err != nil {
		return err
	}
	if actual := hashBytes(data); actual != sha {
		return fmt.Errorf("chunk digest mismatch: got %s want %s", actual, sha)
	}
	if exists, err := s.has(ctx, key); err == nil && exists {
		return nil
	}
	return s.put(ctx, key, data, 0440)
}

func getChunk(ctx context.Context, s rawStore, sha string) ([]byte, error) {
	key, err := chunkRelKey(sha)
	if err != nil {
		return nil, err
	}
	data, err := s.get(ctx, key)
	if err != nil {
		return nil, err
	}
	if actual := hashBytes(data); actual != sha {
		return nil, fmt.Errorf("corrupt chunk %s: digest %s", sha, actual)
	}
	return data, nil
}

func putManifest(ctx context.Context, s rawStore, cpID string, m ChunkManifest) error {
	key, err := manifestRelKey(cpID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return s.put(ctx, key, raw, 0600)
}

func getManifest(ctx context.Context, s rawStore, cpID string) (ChunkManifest, error) {
	key, err := manifestRelKey(cpID)
	if err != nil {
		return ChunkManifest{}, err
	}
	raw, err := s.get(ctx, key)
	if err != nil {
		return ChunkManifest{}, err
	}
	var m ChunkManifest
	return m, json.Unmarshal(raw, &m)
}

// DirChunkStore is a local filesystem / NVMe CAS store for snapshot chunks.
type DirChunkStore struct{ Root string }

func (d DirChunkStore) chunkPath(sha string) (string, error) {
	key, err := chunkRelKey(sha)
	if err != nil {
		return "", err
	}
	return filepath.Join(d.Root, filepath.FromSlash(key)), nil
}

func (d DirChunkStore) has(_ context.Context, key string) (bool, error) {
	_, err := os.Stat(filepath.Join(d.Root, filepath.FromSlash(key)))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (d DirChunkStore) put(_ context.Context, key string, data []byte, mode os.FileMode) error {
	p := filepath.Join(d.Root, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(mode)
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err = os.Rename(tmpName, p); err != nil {
		_ = os.Remove(tmpName)
		if mode == 0440 {
			if _, statErr := os.Stat(p); statErr == nil {
				return nil
			}
		}
		return err
	}
	return nil
}

func (d DirChunkStore) get(_ context.Context, key string) ([]byte, error) {
	return os.ReadFile(filepath.Join(d.Root, filepath.FromSlash(key)))
}

func (d DirChunkStore) HasChunk(ctx context.Context, sha string) (bool, error)             { return hasChunk(ctx, d, sha) }
func (d DirChunkStore) PutChunk(ctx context.Context, sha string, data []byte) error         { return putChunk(ctx, d, sha, data) }
func (d DirChunkStore) GetChunk(ctx context.Context, sha string) ([]byte, error)            { return getChunk(ctx, d, sha) }
func (d DirChunkStore) PutManifest(ctx context.Context, cpID string, m ChunkManifest) error { return putManifest(ctx, d, cpID, m) }
func (d DirChunkStore) GetManifest(ctx context.Context, cpID string) (ChunkManifest, error) { return getManifest(ctx, d, cpID) }

// S3ChunkStore stores content-addressed chunks and manifests in S3/OSS/MinIO.
type S3ChunkStore struct {
	Client         objectClient
	Bucket, Prefix string
}

func (s S3ChunkStore) has(ctx context.Context, key string) (bool, error) {
	_, err := s.Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.Bucket, Key: aws.String(path.Join(s.Prefix, key))})
	if httpStatus(err) == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

func (s S3ChunkStore) put(ctx context.Context, key string, data []byte, _ os.FileMode) error {
	_, err := s.Client.PutObject(ctx, &s3.PutObjectInput{Bucket: &s.Bucket, Key: aws.String(path.Join(s.Prefix, key)), Body: bytes.NewReader(data)})
	return err
}

func (s S3ChunkStore) get(ctx context.Context, key string) ([]byte, error) {
	out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.Bucket, Key: aws.String(path.Join(s.Prefix, key))})
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(out.Body)
}

func (s S3ChunkStore) HasChunk(ctx context.Context, sha string) (bool, error)             { return hasChunk(ctx, s, sha) }
func (s S3ChunkStore) PutChunk(ctx context.Context, sha string, data []byte) error         { return putChunk(ctx, s, sha, data) }
func (s S3ChunkStore) GetChunk(ctx context.Context, sha string) ([]byte, error)            { return getChunk(ctx, s, sha) }
func (s S3ChunkStore) PutManifest(ctx context.Context, cpID string, m ChunkManifest) error { return putManifest(ctx, s, cpID, m) }
func (s S3ChunkStore) GetManifest(ctx context.Context, cpID string) (ChunkManifest, error) { return getManifest(ctx, s, cpID) }

func SplitFileToChunks(ctx context.Context, store ChunkBackend, filePath string, chunkSize int64) (int64, []string, error) {
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	f, err := os.Open(filePath)
	if err != nil {
		return 0, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return 0, nil, err
	}
	total := info.Size()
	hashes, buf := make([]string, 0, (total+chunkSize-1)/chunkSize), make([]byte, chunkSize)
	for off := int64(0); off < total; off += chunkSize {
		chunk := buf[:min(chunkSize, total-off)]
		if _, err := io.ReadFull(f, chunk); err != nil {
			return 0, nil, err
		}
		if isAllZero(chunk) {
			hashes = append(hashes, "")
			continue
		}
		sha := hashBytes(chunk)
		if has, err := store.HasChunk(ctx, sha); err != nil {
			return 0, nil, err
		} else if !has {
			if err := store.PutChunk(ctx, sha, chunk); err != nil {
				return 0, nil, err
			}
		}
		hashes = append(hashes, sha)
	}
	return total, hashes, nil
}

func ReconstructFile(ctx context.Context, store ChunkBackend, hashes []string, chunkSize, totalSize int64, dstPath string) error {
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(totalSize); err != nil {
		return err
	}
	for i, sha := range hashes {
		if sha == "" {
			continue
		}
		data, err := store.GetChunk(ctx, sha)
		if err != nil {
			return fmt.Errorf("chunk %d (%s): %w", i, sha, err)
		}
		if _, err := f.WriteAt(data, int64(i)*chunkSize); err != nil {
			return err
		}
	}
	return f.Sync()
}
