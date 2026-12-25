package microvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/snapshot"
)

// PublishCheckpoint splits a local Firecracker memory+disk checkpoint generation
// into content-addressed 2 MiB chunks and uploads the chunks and manifest.
func PublishCheckpoint(ctx context.Context, taskDir, generation, cpID string, store snapshot.ChunkBackend) (snapshot.ChunkManifest, error) {
	memDir := filepath.Join(taskDir, "memory-"+generation)
	var desc memoryCheckpoint
	if err := storage.ReadJSON(filepath.Join(memDir, "checkpoint.json"), &desc); err != nil {
		return snapshot.ChunkManifest{}, fmt.Errorf("read checkpoint descriptor: %w", err)
	}
	memSize, memChunks, err := snapshot.SplitFileToChunks(ctx, store, filepath.Join(memDir, "memory"), snapshot.DefaultChunkSize)
	if err != nil {
		return snapshot.ChunkManifest{}, fmt.Errorf("chunk memory snapshot: %w", err)
	}
	rootSize, rootChunks, err := snapshot.SplitFileToChunks(ctx, store, filepath.Join(memDir, "root.ext4"), snapshot.DefaultChunkSize)
	if err != nil {
		return snapshot.ChunkManifest{}, fmt.Errorf("chunk root snapshot: %w", err)
	}
	putBlob := func(path string) (string, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(data)
		sha := hex.EncodeToString(sum[:])
		return sha, store.PutChunk(ctx, sha, data)
	}
	stateSHA, err := putBlob(filepath.Join(memDir, "state"))
	if err != nil {
		return snapshot.ChunkManifest{}, fmt.Errorf("upload vmstate: %w", err)
	}
	var hotSHA string
	if st, err := os.Stat(filepath.Join(memDir, "hotpages.bin")); err == nil && st.Size() > 0 {
		if hotSHA, err = putBlob(filepath.Join(memDir, "hotpages.bin")); err != nil {
			return snapshot.ChunkManifest{}, fmt.Errorf("upload hotpages: %w", err)
		}
	}
	manifest := snapshot.ChunkManifest{
		Version: 1, CheckpointID: cpID, Arch: desc.Arch, CPUFingerprint: desc.CPU,
		KernelSHA256: desc.Kernel, FirecrackerSHA: desc.Firecracker, ChunkSize: snapshot.DefaultChunkSize,
		MemorySize: memSize, MemoryChunks: memChunks, RootSize: rootSize, RootChunks: rootChunks,
		StateSHA256: stateSHA, HotPagesSHA256: hotSHA,
	}
	if err := store.PutManifest(ctx, cpID, manifest); err != nil {
		return snapshot.ChunkManifest{}, fmt.Errorf("publish manifest: %w", err)
	}
	return manifest, nil
}

// PrepareChunkedClone materializes state, hotpages, and CoW rootfs for a cross-node cloned sandbox.
func PrepareChunkedClone(ctx context.Context, manifest snapshot.ChunkManifest, dstDir string, store snapshot.ChunkBackend) error {
	if err := os.MkdirAll(dstDir, 0700); err != nil {
		return err
	}
	stateData, err := store.GetChunk(ctx, manifest.StateSHA256)
	if err != nil {
		return fmt.Errorf("fetch vmstate: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "state"), stateData, 0440); err != nil {
		return err
	}
	if manifest.HotPagesSHA256 != "" {
		if hotData, err := store.GetChunk(ctx, manifest.HotPagesSHA256); err == nil {
			_ = os.WriteFile(filepath.Join(dstDir, "hotpages.bin"), hotData, 0600)
		}
	}
	if err := snapshot.ReconstructFile(ctx, store, manifest.RootChunks, manifest.ChunkSize, manifest.RootSize, filepath.Join(dstDir, "root.ext4")); err != nil {
		return fmt.Errorf("reconstruct rootfs: %w", err)
	}
	return nil
}
