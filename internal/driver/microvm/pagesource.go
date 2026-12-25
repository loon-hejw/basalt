package microvm

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/snapshot"
	"golang.org/x/sync/singleflight"
)

// PageSource abstracts guest RAM backing for Firecracker UFFD page serving.
type PageSource interface {
	ReadAt(p []byte, off int64) (int, error)
	PrefetchChunks(ctx context.Context, chunkIndices []uint32)
	Size() int64
	Close() error
}

// FilePageSource serves pages directly from a local memory snapshot file.
type FilePageSource struct {
	f    *os.File
	size int64
}

func OpenFilePageSource(path string) (*FilePageSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &FilePageSource{f: f, size: st.Size()}, nil
}

func (s *FilePageSource) ReadAt(p []byte, off int64) (int, error) { return s.f.ReadAt(p, off) }
func (s *FilePageSource) PrefetchChunks(context.Context, []uint32) {}
func (s *FilePageSource) Size() int64                              { return s.size }
func (s *FilePageSource) Close() error                             { return s.f.Close() }

// TieredChunkPageSource serves UFFD page faults from a 3-tier content-addressed cache:
// L1 local NVMe CAS -> L2 peer workers -> L3 object store.
type TieredChunkPageSource struct {
	manifest   snapshot.ChunkManifest
	l1         snapshot.DirChunkStore
	peers      []string
	peerClient *http.Client
	l3         snapshot.ChunkBackend
	sf         singleflight.Group
	L1Hits, L2Hits, L3Hits, ZeroHits atomic.Uint64
}

func NewTieredChunkPageSource(manifest snapshot.ChunkManifest, l1CacheDir string, peers []string, peerClient *http.Client, l3 snapshot.ChunkBackend) (*TieredChunkPageSource, error) {
	if manifest.ChunkSize <= 0 || manifest.MemorySize < 0 {
		return nil, errors.New("invalid chunk manifest dimensions")
	}
	return &TieredChunkPageSource{
		manifest: manifest, l1: snapshot.DirChunkStore{Root: l1CacheDir},
		peers: peers, peerClient: cmp.Or(peerClient, http.DefaultClient), l3: l3,
	}, nil
}

func (s *TieredChunkPageSource) Size() int64  { return s.manifest.MemorySize }
func (s *TieredChunkPageSource) Close() error { return nil }

func (s *TieredChunkPageSource) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= s.manifest.MemorySize {
		return 0, io.EOF
	}
	total, cs := 0, s.manifest.ChunkSize
	for total < len(p) && off+int64(total) < s.manifest.MemorySize {
		cur := off + int64(total)
		idx := int(cur / cs)
		if idx >= len(s.manifest.MemoryChunks) {
			return total, io.EOF
		}
		inChunkOff := cur % cs
		n := min(int64(len(p)-total), cs-inChunkOff, s.manifest.MemorySize-cur)
		hash := s.manifest.MemoryChunks[idx]
		if hash == "" {
			clear(p[total : total+int(n)])
			s.ZeroHits.Add(1)
			total += int(n)
			continue
		}
		chunkData, err := s.loadChunk(context.Background(), hash)
		if err != nil {
			return total, err
		}
		if int(inChunkOff+n) > len(chunkData) {
			return total, io.ErrUnexpectedEOF
		}
		copy(p[total:total+int(n)], chunkData[inChunkOff:inChunkOff+n])
		total += int(n)
	}
	if total < len(p) {
		return total, io.EOF
	}
	return total, nil
}

func (s *TieredChunkPageSource) PrefetchChunks(ctx context.Context, indices []uint32) {
	if len(indices) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(indices))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, idx := range indices {
		if ctx.Err() != nil {
			break
		}
		if int(idx) >= len(s.manifest.MemoryChunks) {
			continue
		}
		h := s.manifest.MemoryChunks[idx]
		if h == "" {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			_, _ = s.loadChunk(ctx, h)
		})
	}
	wg.Wait()
}

func (s *TieredChunkPageSource) loadChunk(ctx context.Context, hash string) ([]byte, error) {
	if data, err := s.l1.GetChunk(ctx, hash); err == nil {
		s.L1Hits.Add(1)
		return data, nil
	}
	v, err, _ := s.sf.Do(hash, func() (any, error) {
		if data, err := s.l1.GetChunk(ctx, hash); err == nil {
			s.L1Hits.Add(1)
			return data, nil
		}
		for _, peer := range s.peers {
			if data, err := s.fetchFromPeer(ctx, peer, hash); err == nil {
				s.L2Hits.Add(1)
				_ = s.l1.PutChunk(ctx, hash, data)
				return data, nil
			}
		}
		if s.l3 == nil {
			return nil, fmt.Errorf("chunk %s not found in L1/L2 and no L3 backend configured", hash)
		}
		data, err := s.l3.GetChunk(ctx, hash)
		if err != nil {
			return nil, err
		}
		if !verifyChunkDigest(hash, data) {
			return nil, fmt.Errorf("L3 chunk %s digest mismatch", hash)
		}
		s.L3Hits.Add(1)
		_ = s.l1.PutChunk(ctx, hash, data)
		return data, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

func (s *TieredChunkPageSource) fetchFromPeer(ctx context.Context, peerBase, hash string) ([]byte, error) {
	if !snapshot.ValidChunkHash(hash) {
		return nil, fmt.Errorf("invalid chunk hash %q", hash)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(peerBase, "/")+"/internal/chunks/"+hash, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.peerClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("peer %s returned %d", peerBase, resp.StatusCode)
	}
	data, err := safefs.ReadLimited(resp.Body, s.manifest.ChunkSize)
	if err != nil {
		return nil, err
	}
	if !verifyChunkDigest(hash, data) {
		return nil, fmt.Errorf("peer %s chunk %s digest mismatch", peerBase, hash)
	}
	return data, nil
}

func verifyChunkDigest(expected string, data []byte) bool {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]) == expected
}

func ChunkCachePath(cacheRoot, hash string) (string, error) {
	if !snapshot.ValidChunkHash(hash) {
		return "", fmt.Errorf("invalid chunk hash %q", hash)
	}
	return filepath.Join(cacheRoot, "chunks", hash[:2], hash), nil
}
