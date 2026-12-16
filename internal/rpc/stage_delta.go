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

func fullStage(resp *http.Response) bool {
	return resp.StatusCode == http.StatusUnprocessableEntity && resp.Header.Get(StageSyncHeader) == "full"
}

var errStageFull = errors.New("worker requested full stage transfer")

var errStageCacheChanged = errors.New("worker stage content changed during upload")

func (c StageClient) deltaAction(action string) StageClient {
	c.Headers = c.Headers.Clone()
	if c.Headers == nil {
		c.Headers = make(http.Header)
	}
	c.Headers.Set(StageSyncHeader, action)
	return c
}

type stageTransfer struct {
	client StageClient
	root   *os.Root
	input  filetree.Manifest
}

func (c StageClient) offerDelta(ctx context.Context, workspace string) (*stageTransfer, error) {
	probe := c.deltaAction(stageSyncVersion)
	res, err := probe.send(ctx, http.MethodOptions, nil)
	if err != nil {
		return nil, err
	}
	res.Body.Close()
	if fullStage(res) {
		return nil, nil
	}
	switch res.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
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
	if errors.Is(err, filetree.ErrManifestSize) {
		root.Close()
		return nil, nil
	}
	if err != nil {
		root.Close()
		return nil, err
	}
	t := &stageTransfer{c, root, m}
	if err = t.upload(ctx, b); err != nil {
		root.Close()
		if errors.Is(err, errStageCacheChanged) || errors.Is(err, errStageFull) {
			return nil, nil // A full PUT can still safely precede the single command POST.
		}
		return nil, err
	}
	return t, nil
}

func (t *stageTransfer) upload(ctx context.Context, manifest []byte) error {
	for attempt := 0; attempt < 2; attempt++ {
		offer := t.client.deltaAction("offer")
		resp, err := offer.send(ctx, http.MethodPut, bytes.NewReader(manifest))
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
		reader, writer := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := filetree.WriteDelta(writer, t.input, missing, filetree.WorkspaceBlobs(t.root))
			writer.CloseWithError(err)
			done <- err
		}()
		apply := t.client.deltaAction("apply")
		resp, err = apply.send(ctx, http.MethodPut, reader)
		reader.CloseWithError(err)
		produce := <-done
		if err != nil {
			return errors.Join(err, produce)
		}
		resp.Body.Close()
		if fullStage(resp) {
			return errStageFull
		}
		if resp.StatusCode == http.StatusConflict {
			continue
		}
		if resp.StatusCode/100 != 2 {
			return fmt.Errorf("apply stage delta: %s", resp.Status)
		}
		return produce
	}
	return errStageCacheChanged
}

func (t *stageTransfer) download(ctx context.Context, workspace string) (bool, error) {
	input := t.input.Files()
	have, err := filetree.MarshalDigests(slices.Sorted(maps.Keys(input)))
	if errors.Is(err, filetree.ErrManifestSize) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	fetch := t.client.deltaAction("download")
	resp, err := fetch.send(ctx, http.MethodPut, have)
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

// ServeStageDelta adapts both workspace-backed sessions and older guest images
// at the worker edge. The inter-node link carries only missing blobs. The
// existing driver import/export boundary continues to enforce sandbox identity.
var stageScopes keylock.Gates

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
	if err := os.MkdirAll(name, 0700); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	now := time.Now()
	if err := os.Chtimes(name, now, now); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var err error
	switch action {
	case "offer":
		var manifest filetree.Manifest
		manifest, err = filetree.ReadManifest(r.Body, limit)
		if err == nil {
			var missing []string
			for key, e := range manifest.Files() {
				var has bool
				has, err = store.Has(e)
				if err != nil {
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
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusConflict
		}
		if errors.Is(err, filetree.ErrArchiveLimit) {
			code = http.StatusRequestEntityTooLarge
		}
		if errors.Is(err, filetree.ErrManifestSize) {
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
		rd, wr := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := filetree.PackLimited(wr, work, StageFormat, nil, limit)
			wr.CloseWithError(err)
			done <- err
		}()
		req.Method, req.Body, req.ContentLength = http.MethodPut, rd, -1
		req.Header.Set("Content-Type", "application/gzip")
		defer rd.Close()
		legacy.ServeHTTP(w, req)
		rd.Close()
		<-done // legacy has already reported any import error in the response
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
	if err != nil {
		return err
	}
	if err = m.Validate(limit); err != nil {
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
