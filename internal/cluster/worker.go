package cluster

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"github.com/hejw/basalt/internal/tracecontext"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/keylock"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/sandbox/session"
)

type nodeBackend interface {
	forkFiles(http.ResponseWriter, *http.Request, string)
	describe(*Report) error
	apply(context.Context, command) observation
	stage(http.ResponseWriter, *http.Request, string, filetree.BlobStore, int64)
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
	available := make([]string, 0, len(drivers))
	backends := make(map[string]nodeBackend, len(drivers))
	for _, name := range drivers {
		if _, ok := backends[name]; ok {
			return fmt.Errorf("duplicate worker driver %q", name)
		}
		if name == driver.MicroVM {
			backends[name], err = openVM(cfg, opts)
		} else {
			var b driver.Backend
			b, err = local.Open(name, opts)
			if err == nil {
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
	heartbeat := func() error {
		r, e := hostCapacity(cfg)
		if e != nil {
			return e
		}
		r.Protocol = workerProtocol
		r.Drivers = available
		r.Backends = map[string]Offer{}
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
	}
	go func() {
		tick := time.NewTicker(heartbeatEvery)
		defer tick.Stop()
		for ctx.Err() == nil {
			if e := heartbeat(); e != nil && ctx.Err() == nil {
				log.Printf("worker heartbeat: %v", e)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	stageBytes, err := storage.ByteLimit("BASALT_STAGE_CACHE_BYTES", 16<<30)
	if err != nil {
		return err
	}
	stageBudget := storage.CacheBudget{Root: filepath.Join(root, "cluster-stages", cfg.ID), Node: stageBytes, Tenant: stageBytes, Idle: 7 * 24 * time.Hour}
	go func() {
		tick := time.NewTicker(time.Hour)
		defer tick.Stop()
		for {
			if err := stageBudget.Sweep(); err != nil {
				log.Printf("stage cache cleanup: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	var locks keylock.Gates
	starts := make(chan struct{}, cfg.StartSlots)
	mux := http.NewServeMux()
	registerWorkerPreview(mux, backends)
	mux.HandleFunc("POST /internal/command", func(w http.ResponseWriter, r *http.Request) {
		var c command
		if err := decode(http.MaxBytesReader(w, r.Body, rpc.MaxMessage), &c); err != nil || !id.Valid(c.Task.ID) || c.Task.Node != cfg.ID {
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
		operation := c.Op
		if operation == opCall {
			operation = c.Tool.Op
		}
		traced, end := tracecontext.Start(r.Context(), "worker."+operation)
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
	mux.HandleFunc("/internal/fork-files/{driver}/{id}/{part}", func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
		key := r.PathValue("id")
		b := backends[r.PathValue("driver")]
		if !id.Valid(key) || b == nil {
			http.NotFound(w, r)
			return
		}
		release, ok := locks.Enter(r.Context(), key, true)
		if !ok {
			return
		}
		defer release()
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
		defer cancel()
		b.forkFiles(w, r.WithContext(ctx), key)
	})
	mux.HandleFunc("/internal/stage/{driver}/{id}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("id")
		b := backends[r.PathValue("driver")]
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
		if r.Header.Get(rpc.StageSyncHeader) != "" {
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
			store := filetree.BlobStore(filepath.Join(stageBudget.Root, scope))
			b.stage(w, r, key, store, limit)
			return
		}
		b.stage(w, r, key, "", 0)
	})
	return serve(ctx, cfg.Listen, t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !peer(r, controllerName) {
			http.Error(w, "controller certificate required", 403)
			return
		}
		mux.ServeHTTP(w, r)
	}))
}
