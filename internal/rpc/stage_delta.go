package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/keylock"
)

const (
	StageSyncHeader  = "X-Basalt-Stage-Sync"
	StageScopeHeader = "X-Basalt-Stage-Scope"
	stageSyncVersion = "manifest-v1"
)

var (
	errStageFull         = errors.New("worker requested full stage transfer")
	errStageCacheChanged = errors.New("worker stage content changed during upload")
	stageScopes          keylock.Gates
)

func fullStage(resp *http.Response) bool {
	return resp.StatusCode == http.StatusUnprocessableEntity && resp.Header.Get(StageSyncHeader) == "full"
}

func (c StageClient) deltaAction(action string) StageClient {
	c.Headers = cloneHeader(c.Headers)
	c.Headers.Set(StageSyncHeader, action)
	return c
}

type stageTransfer struct {
	client StageClient
	root   *os.Root
	input  filetree.Manifest
}

func (c StageClient) offerDelta(ctx context.Context, workspace string) (*stageTransfer, error) {
	res, err := c.deltaAction(stageSyncVersion).send(ctx, http.MethodOptions, nil)
	if err != nil {
		return nil, err
	}
	res.Body.Close()
	if fullStage(res) || res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusMethodNotAllowed || res.StatusCode == http.StatusNotImplemented {
		return nil, nil
	}
	if res.StatusCode/100 != 2 {
		return nil, fmt.Errorf("stage negotiation: %s", res.Status)
	}
	if res.Header.Get(StageSyncHeader) != stageSyncVersion {
		return nil, nil
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	m, err := filetree.ScanManifest(root)
	if err != nil {
		root.Close()
		return nil, err
	}
	b, err := m.Encode()
	if err != nil {
		root.Close()
		if errors.Is(err, filetree.ErrManifestSize) {
			return nil, nil
		}
		return nil, err
	}
	t := &stageTransfer{c, root, m}
	if err = t.upload(ctx, b); err != nil {
		root.Close()
		if errors.Is(err, errStageCacheChanged) || errors.Is(err, errStageFull) {
			return nil, nil
		}
		return nil, err
	}
	return t, nil
}

func (t *stageTransfer) upload(ctx context.Context, manifest []byte) error {
	for range 2 {
		resp, err := t.client.deltaAction("offer").send(ctx, http.MethodPut, bytes.NewReader(manifest))
		if err != nil {
			return err
		}
		if fullStage(resp) {
			resp.Body.Close()
			return errStageFull
		}
		if resp.StatusCode/100 != 2 {
			resp.Body.Close()
			return fmt.Errorf("stage offer: %s", resp.Status)
		}
		missing, err := filetree.DecodeDigests(resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}
		var conflict bool
		err = pipeStream(
			func(w io.Writer) error { return filetree.WriteDelta(w, t.input, missing, filetree.WorkspaceBlobs(t.root)) },
			func(r io.Reader) error {
				resp, err := t.client.deltaAction("apply").send(ctx, http.MethodPut, r)
				if err != nil {
					return err
				}
				resp.Body.Close()
				if fullStage(resp) {
					return errStageFull
				}
				if resp.StatusCode == http.StatusConflict {
					conflict = true
					return nil
				}
				if resp.StatusCode/100 != 2 {
					return fmt.Errorf("apply stage delta: %s", resp.Status)
				}
				return nil
			},
		)
		if conflict {
			continue
		}
		return err
	}
	return errStageCacheChanged
}

func (t *stageTransfer) download(ctx context.Context, workspace string) (bool, error) {
	input := t.input.Files()
	have, err := filetree.MarshalDigests(slices.Sorted(maps.Keys(input)))
	if err != nil {
		if errors.Is(err, filetree.ErrManifestSize) {
			return false, nil
		}
		return false, err
	}
	resp, err := t.client.deltaAction("download").send(ctx, http.MethodPut, have)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	if fullStage(resp) {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return true, fmt.Errorf("download stage delta: %s", resp.Status)
	}
	limit, err := strconv.ParseInt(resp.Header.Get(StageLimitHeader), 10, 64)
	if err != nil || limit < 1 {
		return true, errors.New("invalid stage delta disk allowance")
	}
	if t.client.MaxBytes > 0 {
		limit = min(limit, t.client.MaxBytes)
	}
	tmp, err := os.MkdirTemp(filepath.Dir(workspace), ".stage-blobs-")
	if err != nil {
		return true, err
	}
	defer os.RemoveAll(tmp)
	store := filetree.BlobStore(tmp)
	out, err := filetree.ReadDelta(resp.Body, store, limit)
	if err != nil {
		return true, err
	}
	return true, filetree.InstallManifest(workspace, out, limit, func(e filetree.ManifestEntry) (io.ReadCloser, error) {
		if local, ok := input[e.Digest]; ok {
			return t.root.Open(local.Path)
		}
		return store.Open(e)
	})
}

type stageExport struct {
	header http.Header
	w      io.Writer
	status int
	left   int64
	err    error
}

func (x *stageExport) Header() http.Header  { return x.header }
func (x *stageExport) WriteHeader(code int) { x.status = code }
func (x *stageExport) Write(b []byte) (int, error) {
	if int64(len(b)) > x.left {
		x.err = filetree.ErrArchiveLimit
		return 0, x.err
	}
	n, err := x.w.Write(b)
	x.left -= int64(n)
	x.err = err
	return n, err
}

func ServeStageDelta(w http.ResponseWriter, r *http.Request, store filetree.BlobStore, limit int64, workspace string, legacy http.Handler) {
	action := r.Header.Get(StageSyncHeader)
	if r.Method == http.MethodOptions && action == stageSyncVersion {
		w.Header().Set(StageSyncHeader, stageSyncVersion)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPut || limit <= 0 {
		http.Error(w, "invalid stage sync request", 400)
		return
	}
	name := string(store)
	release, ok := stageScopes.Shared(r.Context(), name, true)
	if !ok {
		return
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	now := time.Now()
	if err := os.MkdirAll(name, 0700); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if err := os.Chtimes(name, now, now); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var err error
	switch action {
	case "offer":
		var manifest filetree.Manifest
		if manifest, err = filetree.ReadManifest(r.Body, limit); err == nil {
			var missing []string
			for key, e := range manifest.Files() {
				var has bool
				if has, err = store.Has(e); err != nil {
					break
				}
				if !has {
					missing = append(missing, key)
				}
			}
			if err == nil {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(missing)
				return
			}
		}
	case "apply", "download":
		defer func() {
			release()
			release = nil
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer cancel()
			if exclusive, ok := stageScopes.Enter(ctx, name, true); ok {
				defer exclusive()
				if e := store.Trim(limit, nil); e != nil {
					slog.Warn("trim stage cache", "error", e)
				}
			}
		}()
		err = exchangeStage(w, r, store, limit, workspace, legacy, action)
	default:
		err = errors.New("unknown stage sync action")
	}
	if err != nil {
		code := http.StatusBadRequest
		switch {
		case errors.Is(err, os.ErrNotExist):
			code = http.StatusConflict
		case errors.Is(err, filetree.ErrArchiveLimit):
			code = http.StatusRequestEntityTooLarge
		case errors.Is(err, filetree.ErrManifestSize):
			code = http.StatusUnprocessableEntity
			w.Header().Set(StageSyncHeader, "full")
		}
		http.Error(w, err.Error(), code)
	}
}

func exchangeStage(w http.ResponseWriter, r *http.Request, store filetree.BlobStore, limit int64, work string, legacy http.Handler, action string) error {
	if work == "" {
		dir, err := os.MkdirTemp("", "basalt-stage-sync-")
		if err != nil {
			return err
		}
		defer filetree.RemoveTree(dir)
		work = filepath.Join(dir, "workspace")
		if err = os.Mkdir(work, 0700); err != nil {
			return err
		}
	}
	req := r.Clone(r.Context())
	req.Header.Del(StageSyncHeader)
	req.Header.Del(StageScopeHeader)
	req.Header.Set(StageLimitHeader, strconv.FormatInt(limit, 10))
	if action == "apply" {
		m, err := store.Receive(r.Body, limit)
		if err != nil {
			return err
		}
		if err = filetree.InstallManifest(work, m, limit, store.Open); err != nil {
			return err
		}
		if legacy == nil {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		_ = pipeStream(
			func(wr io.Writer) error { return filetree.PackLimited(wr, work, StageFormat, nil, limit) },
			func(rd io.Reader) error {
				req.Method, req.Body, req.ContentLength = http.MethodPut, io.NopCloser(rd), -1
				req.Header.Set("Content-Type", "application/gzip")
				legacy.ServeHTTP(w, req)
				return nil
			},
		)
		return nil
	}
	have, err := filetree.DecodeDigests(r.Body)
	if err != nil {
		return err
	}
	if legacy != nil {
		if err := exportStageWorkspace(legacy, req, work, limit); err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(work)
	if err != nil {
		return err
	}
	defer root.Close()
	m, err := filetree.ScanManifest(root)
	if err != nil || m.Validate(limit) != nil {
		if err == nil {
			err = m.Validate(limit)
		}
		return err
	}
	if _, err = m.Encode(); err != nil {
		return err
	}
	if err = store.Remember(m, root); err != nil {
		return err
	}
	send := map[string]bool{}
	for key := range m.Files() {
		if !have[key] {
			send[key] = true
		}
	}
	w.Header().Set("Content-Type", "application/vnd.basalt.stage-delta+gzip")
	w.Header().Set(StageLimitHeader, strconv.FormatInt(limit, 10))
	if err = filetree.WriteDelta(w, m, send, filetree.WorkspaceBlobs(root)); err != nil {
		panic(http.ErrAbortHandler)
	}
	return nil
}

func exportStageWorkspace(legacy http.Handler, req *http.Request, work string, limit int64) (err error) {
	req.Method, req.Body, req.ContentLength = http.MethodGet, http.NoBody, 0
	archive, err := os.CreateTemp(filepath.Dir(work), "export-")
	if err != nil {
		return err
	}
	defer archive.Close()
	dst := &stageExport{header: make(http.Header), w: archive, status: 200, left: limit}
	defer func() {
		if p := recover(); p != nil {
			if p != http.ErrAbortHandler {
				panic(p)
			}
			err = errors.Join(io.ErrUnexpectedEOF, dst.err)
		}
	}()
	legacy.ServeHTTP(dst, req)
	if dst.err != nil {
		return dst.err
	}
	if dst.status != 200 {
		return fmt.Errorf("workspace export returned HTTP %d", dst.status)
	}
	if _, err = archive.Seek(0, 0); err != nil {
		return err
	}
	return filetree.UnpackLimited(archive, work, StageFormat, limit)
}
