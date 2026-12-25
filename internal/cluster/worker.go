package cluster

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/keylock"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/preview"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/sandbox/session"
	"github.com/hejw/basalt/internal/snapshot"
	"github.com/hejw/basalt/internal/tracecontext"
	"golang.org/x/sync/errgroup"
)

const opJob = "job-once"

type jobReceipt struct {
	Assignment string       `json:"assignment"`
	Completed  *observation `json:"completed,omitempty"`
}

func runJobOnce(ctx context.Context, directory string, t Task, apply func(context.Context, command) observation) observation {
	failed := func(err error) observation { return observation{Error: err.Error()} }
	if t.Spec.Kind != "job" || t.State != "executing" {
		return failed(errors.New("invalid job assignment"))
	}
	raw, err := json.Marshal([]any{t.ID, t.Node, t.Tenant, t.Owner, t.Spec})
	if err != nil {
		return failed(err)
	}
	key, dir := fmt.Sprintf("%x", sha256.Sum256(raw)), filepath.Join(directory, t.ID)
	lock, err := storage.Lock(filepath.Join(dir, "lock"), false, 0700)
	if err != nil {
		return failed(err)
	}
	defer lock.Close()
	path := filepath.Join(dir, "receipt.json")
	var receipt jobReceipt
	switch err = storage.ReadJSON(path, &receipt); {
	case err == nil:
		if receipt.Assignment != key {
			return failed(errors.New("job assignment changed"))
		}
		if receipt.Completed != nil {
			return *receipt.Completed
		}
		return observation{Result: &rpc.Result{OutcomeUnknown: true, Error: "worker stopped before recording the command result"}}
	case !errors.Is(err, os.ErrNotExist):
		return failed(err)
	}
	receipt.Assignment = key
	if err := storage.WriteJSON(path, receipt, 0700, 0600); err != nil {
		return failed(err)
	}
	out := apply(ctx, command{Op: opCall, Task: t, Tool: rpc.Request{Op: rpc.OpExec, Args: t.Spec.Args, Timeout: t.Spec.Timeout}})
	if out.Result == nil {
		out.Result = &rpc.Result{OutcomeUnknown: true, Error: "worker could not verify the command result: " + out.Error}
	}
	receipt.Completed = &out
	if err := storage.WriteJSON(path, receipt, 0700, 0600); err != nil {
		return failed(err)
	}
	return out
}

type nodeBackend interface {
	forkFiles(http.ResponseWriter, *http.Request, string)
	describe(*Report) error
	apply(context.Context, command) observation
	stage(http.ResponseWriter, *http.Request, string, filetree.BlobStore, int64)
}

type previewBackend interface {
	servePreview(http.ResponseWriter, *http.Request, string, int)
}

func runTicker(ctx context.Context, every time.Duration, label string, fn func() error) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for ctx.Err() == nil {
		if err := fn(); err != nil && ctx.Err() == nil {
			log.Printf("%s: %v", label, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func measureMS(fn func() error) (int64, error) {
	begin := time.Now()
	err := fn()
	return time.Since(begin).Milliseconds(), err
}

func finalizeObservation(out observation, inspect func() (string, error), opErr error) observation {
	state, err := inspect()
	out.State = state
	if err = errors.Join(opErr, err); err != nil {
		out.Error = err.Error()
	}
	return out
}

func applyOps(ctx context.Context, c command, inspect func(context.Context, Task) (string, error), fn func(state string, out *observation) (bool, error)) observation {
	state, err := inspect(ctx, c.Task)
	out := observation{State: state}
	if err != nil {
		out.Error = err.Error()
		return out
	}
	if c.Op == opStatus {
		return out
	}
	if done, opErr := fn(state, &out); done {
		return out
	} else {
		return finalizeObservation(out, func() (string, error) { return inspect(ctx, c.Task) }, opErr)
	}
}

func forwardGuestStage(rw http.ResponseWriter, r *http.Request, socket string, store filetree.BlobStore, limit int64) {
	forward := rpc.Local(socket).Stage().Forward
	if store != "" {
		rpc.ServeStageDelta(rw, r, store, limit, "", http.HandlerFunc(forward))
		return
	}
	forward(rw, r)
}

func sourceTask(t Task) Task {
	t.Tenant, t.Owner, t.Spec = poolTenant, "pool", neutralSpec(t.Spec)
	return t
}

func discardBinding(ctx context.Context, t Task, inspect func(context.Context, Task) (string, error), apply func(context.Context, command) observation) observation {
	state, err := inspect(ctx, t)
	if err != nil {
		t = sourceTask(t)
		state, err = inspect(ctx, t)
	}
	if err != nil {
		return observation{Error: err.Error()}
	}
	if state == taskstate.Absent {
		return observation{State: state}
	}
	if state != taskstate.Stopped && state != taskstate.Created {
		if out := apply(ctx, command{Task: t, Op: opStop}); out.Error != "" {
			return out
		}
	}
	return apply(ctx, command{Task: t, Op: opRemove})
}

func allowsLocalPreview(spec *driver.Spec, r *http.Request, port int) bool {
	return spec != nil && spec.Mode == driver.ModeSession && spec.Tenant != "" && spec.Owner != "" &&
		spec.Tenant == r.Header.Get(preview.TenantHeader) && spec.Owner == r.Header.Get(preview.OwnerHeader) && spec.Policy.PermitsPreview(port)
}

func forwardGuestPreview(out http.ResponseWriter, r *http.Request, port int, transport http.RoundTripper) {
	traced := tracecontext.Transport{Base: transport, Name: "basalt.preview.guest"}
	probe, _ := http.NewRequestWithContext(r.Context(), http.MethodHead, "http://guest/preview", nil)
	resp, err := traced.RoundTrip(probe)
	if err != nil {
		http.Error(out, "guest unavailable", http.StatusBadGateway)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get(preview.ProbeHeader) != "1" {
		http.Error(out, "this guest does not support preview", http.StatusConflict)
		return
	}
	if r.Method == http.MethodHead && r.Header.Get(preview.ProbeHeader) == "1" {
		out.Header().Set(preview.ProbeHeader, "1")
		out.WriteHeader(http.StatusNoContent)
		return
	}
	preview.Forward(out, r, traced, url.URL{Scheme: "http", Host: "guest", Path: "/preview/" + strconv.Itoa(port)}, r.Header.Get(preview.PathHeader), r.Header.Get(preview.TenantHeader), r.Header.Get(preview.OwnerHeader), false)
}

func RunWorker(ctx context.Context, cfg WorkerConfig, exe string) error {
	if !validWorker(cfg.ID) || !endpoint(cfg.Server) || cfg.Listen == "" || cfg.CPUs <= 0 || cfg.Memory <= 0 || cfg.StartSlots <= 0 {
		return errors.New("invalid worker identity, endpoint or capacity")
	}
	opts := local.Options{StateRoot: cfg.StateRoot, VMConfig: cfg.VMConfig, Bundle: cfg.Bundle, Executable: exe}
	root, err := opts.Root()
	if err != nil {
		return err
	}
	opts.SessionDir = filepath.Join(root, "cluster-sessions", cfg.ID, "tasks")
	drivers := slices.Clone(cfg.Drivers)
	if len(drivers) == 0 {
		drivers = defaultDrivers(cfg)
	}
	available, backends := make([]string, 0, len(drivers)), make(map[string]nodeBackend, len(drivers))
	for _, name := range drivers {
		if _, ok := backends[name]; ok {
			return fmt.Errorf("duplicate worker driver %q", name)
		}
		if name == driver.MicroVM {
			backends[name], err = openVM(cfg, opts)
		} else if b, e := local.Open(name, opts); e != nil {
			err = e
		} else {
			var sb *session.Backend
			switch v := b.(type) {
			case *container.Backend:
				sb = v.Sessions
			case *session.Backend:
				sb = v
			default:
				return fmt.Errorf("unsupported worker driver %q", name)
			}
			if !sb.Manager.HasBundle() && !sb.Caps.SupportsOCIImages {
				return errors.New("native worker requires an offline bundle")
			}
			if err = sb.Doctor(ctx); err == nil {
				backends[name] = sessionWorker{sb}
			}
		}
		if err != nil {
			if len(cfg.Drivers) > 0 || len(drivers) == 1 {
				return fmt.Errorf("worker driver %s: %w", name, err)
			}
			log.Printf("worker driver %s unavailable: %v", name, err)
			continue
		}
		available = append(available, name)
	}
	if len(available) == 0 {
		return errors.New("no usable isolation driver on this worker")
	}
	t, err := cfg.TLS.config()
	if err != nil {
		return err
	}
	t.ClientAuth = tls.RequireAndVerifyClientCert
	uplink := client(t, controllerName)
	defer uplink.CloseIdleConnections()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go runTicker(ctx, heartbeatEvery, "worker heartbeat", func() error {
		r, e := hostCapacity(cfg)
		if e != nil {
			return e
		}
		r.Protocol, r.Drivers, r.Backends = workerProtocol, available, map[string]Offer{}
		for _, name := range available {
			if e = backends[name].describe(&r); e != nil {
				return e
			}
		}
		for name, offer := range r.Backends {
			offer.JobReceipts = true
			r.Backends[name] = offer
		}
		c, done := context.WithTimeout(ctx, heartbeatEvery)
		defer done()
		return post(c, uplink, cfg.Server+"/internal/nodes/"+cfg.ID, r, nil)
	})
	stageBytes, err := storage.ByteLimit("BASALT_STAGE_CACHE_BYTES", 16<<30)
	if err != nil {
		return err
	}
	stageBudget := storage.CacheBudget{Root: filepath.Join(root, "cluster-stages", cfg.ID), Node: stageBytes, Tenant: stageBytes, Idle: 7 * 24 * time.Hour}
	go runTicker(ctx, time.Hour, "stage cache cleanup", stageBudget.Sweep)

	var locks keylock.Gates
	starts := make(chan struct{}, cfg.StartSlots)
	withBackend := func(fn func(http.ResponseWriter, *http.Request, nodeBackend, string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			key, b := r.PathValue("id"), backends[r.PathValue("driver")]
			if !id.Valid(key) || b == nil {
				http.NotFound(w, r)
				return
			}
			release, ok := locks.Enter(r.Context(), key, true)
			if !ok {
				return
			}
			defer release()
			_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
			fn(w, r, b, key)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/preview/{driver}/{id}/{port}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("id")
		port, err := strconv.Atoi(r.PathValue("port"))
		b, ok := backends[r.PathValue("driver")].(previewBackend)
		if err != nil || !ok || !id.Valid(key) || !policy.ValidPreviewPort(port) {
			http.Error(w, "invalid preview target", http.StatusForbidden)
			return
		}
		b.servePreview(w, r, key, port)
	})
	mux.HandleFunc("POST /internal/command", func(w http.ResponseWriter, r *http.Request) {
		c, err := decodeBody[command](w, r, rpc.MaxMessage, "invalid assignment")
		if err != nil || !id.Valid(c.Task.ID) || c.Task.Node != cfg.ID {
			http.Error(w, "invalid assignment", 400)
			return
		}
		b := backends[c.Task.Spec.backend()]
		if b == nil {
			http.Error(w, "worker does not offer assigned driver", 409)
			return
		}
		enter := locks.Enter
		if c.Op == opCall && (c.Tool.ReadOnly() || c.Tool.Op == rpc.OpExec) {
			enter = locks.Shared
		}
		release, ok := enter(r.Context(), c.Task.ID, true)
		if !ok {
			return
		}
		defer release()
		op := c.Op
		if op == opCall {
			op = c.Tool.Op
		}
		traced, end := tracecontext.Start(r.Context(), "worker."+op)
		defer end()
		r = r.WithContext(traced)
		if c.Op == opStart || c.Op == opResume || c.Op == "fork" {
			select {
			case starts <- struct{}{}:
				defer func() { <-starts }()
			case <-r.Context().Done():
				return
			}
		}
		if c.Op == opCall && c.Tool.Op == rpc.OpExec && r.Header.Get("Accept") == rpc.ExecStreamType {
			rpc.ServeExecStream(r.Context(), w, func(ctx context.Context, stdout, stderr io.Writer) any {
				c.Tool.Stdout, c.Tool.Stderr = stdout, stderr
				return b.apply(ctx, c)
			})
			return
		}
		jobs := filepath.Join(root, "cluster-jobs", cfg.ID)
		if c.Op == opJob {
			jsonReply(w, 200, runJobOnce(tracecontext.With(ctx, tracecontext.Value(r.Context())), jobs, c.Task, b.apply))
			return
		}
		out := b.apply(r.Context(), c)
		if c.Op == opRemove && c.Task.JobReceipt && out.State == "absent" && out.Error == "" {
			if err := os.RemoveAll(filepath.Join(jobs, c.Task.ID)); err != nil {
				out.Error = err.Error()
			}
		}
		jsonReply(w, 200, out)
	})
	mux.HandleFunc("/internal/fork-files/{driver}/{id}/{part}", withBackend(func(w http.ResponseWriter, r *http.Request, b nodeBackend, key string) {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
		defer cancel()
		b.forkFiles(w, r.WithContext(ctx), key)
	}))
	mux.HandleFunc("/internal/stage/{driver}/{id}", withBackend(func(w http.ResponseWriter, r *http.Request, b nodeBackend, key string) {
		if r.Header.Get(rpc.StageSyncHeader) == "" {
			b.stage(w, r, key, "", 0)
			return
		}
		scope := r.Header.Get(rpc.StageScopeHeader)
		if !filetree.DigestValid(scope) {
			http.Error(w, "missing stage scope", 400)
			return
		}
		limit, _ := strconv.ParseInt(r.Header.Get(rpc.StageLimitHeader), 10, 64)
		if limit > stageBytes/2 {
			w.Header().Set(rpc.StageSyncHeader, "full")
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if r.Method != http.MethodOptions {
			if limit <= 0 {
				http.Error(w, "invalid stage limit", 400)
				return
			}
			reserve := limit
			if r.Header.Get(rpc.StageSyncHeader) == "offer" {
				reserve = 0
			}
			hold, err := stageBudget.Reserve("", []string{scope}, reserve)
			if err != nil {
				if errors.Is(err, storage.ErrCacheBusy) || errors.Is(err, storage.ErrCacheCapacity) {
					w.Header().Set(rpc.StageSyncHeader, "full")
					w.WriteHeader(http.StatusUnprocessableEntity)
					return
				}
				http.Error(w, err.Error(), http.StatusInsufficientStorage)
				return
			}
			defer hold.Close()
		}
		b.stage(w, r, key, filetree.BlobStore(filepath.Join(stageBudget.Root, scope)), limit)
	}))
	chunkCache := snapshot.DirChunkStore{Root: filepath.Join(root, "cluster-chunks", cfg.ID)}
	mux.HandleFunc("GET /internal/chunks/{sha256}", func(w http.ResponseWriter, r *http.Request) {
		sha := r.PathValue("sha256")
		if !snapshot.ValidChunkHash(sha) {
			http.Error(w, "invalid chunk digest", http.StatusBadRequest)
			return
		}
		data, err := chunkCache.GetChunk(r.Context(), sha)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("POST /internal/batch-clone", func(w http.ResponseWriter, r *http.Request) {
		req, err := decodeBody[batchCloneRequest](w, r, rpc.MaxMessage, "invalid batch-clone request")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		obs := make([]observation, len(req.Tasks))
		var g errgroup.Group
		for i, task := range req.Tasks {
			g.Go(func() error {
				b := backends[task.Spec.backend()]
				if b == nil {
					obs[i] = observation{Error: "driver unavailable on worker"}
					return nil
				}
				select {
				case starts <- struct{}{}:
					defer func() { <-starts }()
				case <-r.Context().Done():
					obs[i] = observation{Error: r.Context().Err().Error()}
					return nil
				}
				obs[i] = b.apply(r.Context(), command{Op: "fork", Task: task, CheckpointID: req.CheckpointID})
				return nil
			})
		}
		_ = g.Wait()
		jsonReply(w, http.StatusOK, batchCloneResponse{Observations: obs})
	})
	mux.HandleFunc("POST /internal/batch-remove", func(w http.ResponseWriter, r *http.Request) {
		req, err := decodeBody[batchRemoveRequest](w, r, rpc.MaxMessage, "invalid batch-remove request")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var g errgroup.Group
		for _, task := range req.Tasks {
			g.Go(func() error {
				if b := backends[task.Spec.backend()]; b != nil {
					_ = b.apply(r.Context(), command{Op: opRemove, Task: task})
				}
				return nil
			})
		}
		_ = g.Wait()
		w.WriteHeader(http.StatusNoContent)
	})
	return serve(ctx, cfg.Listen, t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !peer(r, controllerName) {
			http.Error(w, "controller certificate required", 403)
			return
		}
		mux.ServeHTTP(w, r)
	}))
}
