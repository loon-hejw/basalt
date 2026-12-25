package microvm

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/egress"
	"github.com/hejw/basalt/internal/procman"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/snapshot"
)

const opBindWarm = "bind-warm-member"

type bindingRequest struct {
	ctx   context.Context
	spec  driver.Spec
	reply chan error
}

type toolServer struct {
	completionIDs   []string
	server          *http.Server
	mu              sync.Mutex
	closed          bool
	active          sync.WaitGroup
	cancel          context.CancelFunc
	cachedProcesses int
	usedProcesses   bool
	completions     map[string]*cacheCompletion
}

func (t *toolServer) admit() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.active.Add(1)
	return true
}

func (t *toolServer) pause(checkCaches bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if checkCaches && t.cachedProcesses > 0 {
		return errors.New("active dependency cache lease")
	}
	t.closed = true
	return nil
}

func (t *toolServer) reopen() { t.mu.Lock(); t.closed = false; t.mu.Unlock() }

func (t *toolServer) handler(next rpc.Handler) rpc.Handler {
	return func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
		if !t.admit() {
			return rpc.Result{}, errors.New("task is stopping")
		}
		defer t.active.Done()
		return next(ctx, r)
	}
}

func (t *toolServer) httpHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !t.admit() {
			http.Error(w, "task is stopping", http.StatusServiceUnavailable)
			return
		}
		defer t.active.Done()
		next.ServeHTTP(w, r)
	})
}

func (t *toolServer) stopAccepting() {
	t.mu.Lock()
	t.closed = true
	if t.cancel != nil {
		t.cancel()
	}
	t.mu.Unlock()
}

func (t *toolServer) close() { t.stopAccepting(); _ = t.server.Close(); t.active.Wait() }

func (t *toolServer) drain(timeout time.Duration) error {
	t.stopAccepting()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return t.drainContext(ctx)
}

func (t *toolServer) drainContext(ctx context.Context) error {
	t.stopAccepting()
	if t.server != nil {
		if err := t.server.Shutdown(ctx); err != nil {
			return err
		}
	}
	done := make(chan struct{})
	go func() { t.active.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *supervisor) startTools(ctx context.Context) (*toolServer, error) {
	revisions, err := s.prepareWorkspace(ctx)
	if err != nil {
		return nil, err
	}
	return s.listenTools(revisions)
}

func (s *supervisor) listenTools(revisions snapshot.Backend) (*toolServer, error) {
	hasCaches := s.task.Spec != nil && len(s.task.Spec.CacheMounts) != 0
	listener, err := netutil.PrivateListener(filepath.Join(s.local, "tools.sock"), s.uid)
	if err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.Background())
	tools := &toolServer{cancel: cancel}
	var stage http.Handler
	if s.task.Spec != nil && s.task.Spec.Mode == "job" {
		stage = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !tools.admit() {
				http.Error(w, "task is stopping", 409)
				return
			}
			defer tools.active.Done()
			if hasCaches && (r.Method == http.MethodPut || r.Method == http.MethodPost) {
				if err := s.machine.lockMutation(r.Context()); err != nil {
					http.Error(w, err.Error(), http.StatusRequestTimeout)
					return
				}
				defer s.machine.unlockMutation()
			}
			r.Header.Set(rpc.StageLimitHeader, fmt.Sprint(int64(s.task.Disk)<<30))
			if r.Method == http.MethodPost && hasCaches {
				rpc.StageHandler{Run: s.runCacheStage}.ServeHTTP(w, r)
				return
			}
			s.machine.guest.Stage().Forward(w, r)
		})
	}
	base := s.toolHandler(revisions, hasCaches)
	if hasCaches {
		tools.completions = make(map[string]*cacheCompletion)
		next := base
		base = func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
			if r.Op == rpc.OpProcessStart {
				return s.startCachedProcess(ctx, lifetime, tools, r)
			}
			result, err := next(ctx, r)
			if err == nil {
				err = tools.cacheResult(r, &result)
			}
			return result, err
		}
	}
	taskDir := s.store.task(s.task.ID)
	observed := func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
		if rpc.IsProcessOp(r.Op) && s.task.Spec != nil && s.task.Spec.Mode == "job" {
			return rpc.Result{}, rpc.ErrUnknownTool
		}
		if r.Op == rpc.OpProcessStart {
			tools.mu.Lock()
			tools.usedProcesses = true
			tools.mu.Unlock()
		}
		switch r.Op {
		case rpc.OpLog, rpc.OpLogs:
			return rpc.ExecutionLogs(taskDir, r)
		case rpc.OpExec:
			return rpc.RecordExec(taskDir, func() (rpc.Result, error) { return base(ctx, r) })
		case rpc.OpTree:
			r.TreeDeny = nil
			if s.task.Spec != nil && s.task.Spec.Policy != nil {
				r.TreeDeny = s.task.Spec.Policy.DenyRead
			}
		}
		return base(ctx, r)
	}
	tools.server = rpc.Serve(listener, tools.handler(s.withBranchLease(observed)), nil, stage)
	return tools, nil
}

func (s *supervisor) prepareWorkspace(ctx context.Context) (snapshot.Backend, error) {
	if s.task.Workspace == nil {
		return nil, nil
	}
	profile := snapshot.Profile{Directory: s.store.path}
	if configured := s.config.Profiles[s.task.Storage].WorkspaceStorage; configured != nil {
		profile = *configured
	}
	backend, err := profile.Open(ctx)
	if err != nil {
		return nil, err
	}
	revisions, err := snapshot.ForWorkspace(backend, *s.task.Workspace)
	if err != nil {
		return nil, err
	}
	if err = revisions.CheckConditions(ctx); err != nil || s.machine.restore != nil {
		return revisions, err
	}
	state, err := s.machine.guest.Call(ctx, rpc.Request{Op: rpc.OpWorkspacePrepare})
	if err != nil {
		return nil, fmt.Errorf("prepare workspace (requires a workspace-capable guest template): %w", err)
	}
	if state.Stdout == "new" {
		_, err = rpc.UpdateWorkspace(ctx, revisions, s.machine.guest, rpc.Request{Op: rpc.WorkspaceSync})
	}
	return revisions, err
}

func (m *machine) lockMutation(ctx context.Context) error {
	select {
	case m.mutations <- struct{}{}:
		if err := ctx.Err(); err != nil {
			m.unlockMutation()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *machine) unlockMutation() { <-m.mutations }

func (m *machine) installPackages(ctx context.Context, r rpc.Request) (rpc.Result, error) {
	if !m.install {
		return rpc.Result{}, errors.New("package installation is disabled")
	}
	if err := seq(func() error { return rpc.ValidatePackages(r.Args) }, func() error { return m.lockMutation(ctx) }); err != nil {
		return rpc.Result{}, err
	}
	defer m.unlockMutation()
	return m.guest.Call(ctx, rpc.Request{Op: rpc.OpInstall, Args: r.Args})
}

func (s *supervisor) toolHandler(revisions snapshot.Backend, hasCaches bool) rpc.Handler {
	var calls sync.RWMutex
	enabled, managed, guest := s.task.Workspace != nil, s.task.ClusterManaged, s.machine.guest
	return func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
		if r.Op == rpc.OpWorkspaceEnabled {
			return rpc.Result{Stdout: strconv.FormatBool(enabled)}, nil
		}
		if err := r.ValidateTool(); err != nil {
			return rpc.Result{}, err
		}
		if rpc.IsProcessOp(r.Op) {
			if r.Op == rpc.OpProcessStart {
				if err := s.processSpec(&r); err != nil {
					return rpc.Result{}, err
				}
			}
			return guest.Call(ctx, r)
		}
		if r.IsWorkspace() {
			if err := s.ensureProcessesIdle(ctx); err != nil {
				return rpc.Result{}, err
			}
		}
		if (managed || hasCaches) && !r.ReadOnly() {
			if err := s.machine.lockMutation(ctx); err != nil {
				return rpc.Result{}, err
			}
			defer s.machine.unlockMutation()
		}
		if r.IsWorkspace() {
			if !enabled {
				return rpc.Result{}, errors.New("create this task with --workspace")
			}
			calls.Lock()
			defer calls.Unlock()
			return rpc.UpdateWorkspace(ctx, revisions, guest, r)
		}
		if managed || enabled {
			calls.RLock()
			defer calls.RUnlock()
		}
		if r.Op == rpc.OpExec {
			if err := s.processSpec(&r); err != nil {
				return rpc.Result{}, err
			}
			return s.withCaches(ctx, func(ctx context.Context) (rpc.Result, error) { return guest.Call(ctx, r) })
		}
		return guest.Call(ctx, r)
	}
}

func (s *supervisor) processSpec(r *rpc.Request) error {
	if spec := s.task.Spec; spec != nil {
		r.Env, r.WorkingDir = append(slices.Clone(spec.Env), r.Env...), cmp.Or(r.WorkingDir, spec.WorkingDir)
		return spec.Policy.CheckEnv(r.Env)
	}
	return nil
}

func (s *supervisor) startCachedProcess(ctx, lifetime context.Context, tools *toolServer, r rpc.Request) (rpc.Result, error) {
	if err := seq(r.ValidateTool, func() error { return s.processSpec(&r) }); err != nil {
		return rpc.Result{}, err
	}
	tools.mu.Lock()
	if tools.closed {
		tools.mu.Unlock()
		return rpc.Result{}, errors.New("task is stopping")
	}
	tools.cachedProcesses++
	tools.active.Add(1)
	tools.mu.Unlock()
	type reply struct {
		res rpc.Result
		err error
	}
	started := make(chan reply, 1)
	work, stop := context.WithCancel(lifetime)
	detach := context.AfterFunc(ctx, stop)
	go func() {
		defer tools.active.Done()
		defer func() { tools.mu.Lock(); tools.cachedProcesses--; tools.mu.Unlock() }()
		defer stop()
		defer detach()
		if err := s.machine.lockMutation(work); err != nil {
			started <- reply{err: err}
			return
		}
		defer s.machine.unlockMutation()
		var completion *cacheCompletion
		_, err := s.withCaches(work, func(c context.Context) (rpc.Result, error) {
			res, err := s.machine.guest.Call(c, r)
			if err != nil {
				return rpc.Result{}, err
			}
			var p rpc.ProcessInfo
			if err = json.Unmarshal(res.Data, &p); err != nil {
				return rpc.Result{}, err
			}
			detach()
			completion = &cacheCompletion{}
			tools.mu.Lock()
			if len(tools.completionIDs) == procman.MaxHandles {
				delete(tools.completions, tools.completionIDs[0])
				tools.completionIDs = tools.completionIDs[1:]
			}
			tools.completionIDs = append(tools.completionIDs, p.ID)
			tools.completions[p.ID] = completion
			tools.mu.Unlock()
			started <- reply{res: res}
			tick := time.NewTicker(75 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-work.Done():
					kill, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					_, _ = s.machine.guest.Call(kill, rpc.Request{Op: rpc.OpProcessSignal, ProcessID: p.ID, Signal: "KILL"})
					cancel()
					return rpc.Result{}, work.Err()
				case <-tick.C:
					result, err := s.machine.guest.Call(c, rpc.Request{Op: rpc.OpProcessList})
					if err != nil {
						return rpc.Result{}, err
					}
					var handles []rpc.ProcessInfo
					if err = json.Unmarshal(result.Data, &handles); err != nil {
						return rpc.Result{}, err
					}
					for _, h := range handles {
						if h.ID == p.ID && h.ExitCode != nil {
							return rpc.Result{ExitCode: *h.ExitCode}, nil
						}
					}
				}
			}
		})
		if completion == nil {
			started <- reply{err: err}
			return
		}
		tools.mu.Lock()
		completion.done, completion.err = true, err
		tools.mu.Unlock()
	}()
	select {
	case out := <-started:
		return out.res, out.err
	case <-ctx.Done():
		return rpc.Result{}, ctx.Err()
	case <-lifetime.Done():
		return rpc.Result{}, lifetime.Err()
	}
}

type cacheCompletion struct {
	done bool
	err  error
}

func (t *toolServer) cacheResult(r rpc.Request, result *rpc.Result) error {
	if r.Op != rpc.OpProcessList && r.Op != rpc.OpProcessRead {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	override := func(p *rpc.ProcessInfo) {
		if c := t.completions[p.ID]; c != nil {
			if !c.done {
				p.State, p.ExitCode, p.Signal = "running", nil, ""
			} else if c.err != nil {
				p.Error, p.State = c.err.Error(), "exited"
				if p.ExitCode == nil || *p.ExitCode == 0 {
					code := 1
					p.ExitCode = &code
				}
			}
		}
	}
	var err error
	if r.Op == rpc.OpProcessRead {
		var page rpc.ProcessPage
		if err = json.Unmarshal(result.Data, &page); err != nil {
			return err
		}
		override(&page.Info)
		result.Data, err = json.Marshal(page)
	} else {
		var handles []rpc.ProcessInfo
		if err = json.Unmarshal(result.Data, &handles); err != nil {
			return err
		}
		for i := range handles {
			override(&handles[i])
		}
		result.Data, err = json.Marshal(handles)
	}
	return err
}

func (t *toolServer) retireProcesses(ctx context.Context, guest *rpc.Client) error {
	t.mu.Lock()
	used := t.usedProcesses
	t.mu.Unlock()
	if !used {
		return nil
	}
	if _, err := guest.Call(ctx, rpc.Request{Op: rpc.OpProcessReset}); !errors.Is(err, rpc.ErrUnknownTool) {
		return err
	}
	return nil
}

func (s *supervisor) ensureProcessesIdle(ctx context.Context) error {
	res, err := s.machine.guest.Call(ctx, rpc.Request{Op: rpc.OpProcessList})
	if errors.Is(err, rpc.ErrUnknownTool) {
		return nil
	}
	if err != nil {
		return err
	}
	return rpc.CheckIdleProcesses(res)
}

func (s *supervisor) withCaches(ctx context.Context, run func(context.Context) (rpc.Result, error)) (result rpc.Result, err error) {
	spec := s.task.Spec
	if spec == nil || len(spec.CacheMounts) == 0 {
		return run(ctx)
	}
	if err := s.machine.deleteGuestCaches(ctx, s.machine.pendingDeletes); err != nil {
		return result, fmt.Errorf("clean previous guest cache checkout: %w", err)
	}
	guest := s.machine.guest
	scope := spec.CacheScope(s.task.TemplateVersion + "/" + s.task.ImageKey)
	if !s.task.ClusterManaged && scope.Owner == "" {
		scope.Tenant, scope.Owner = "local", fmt.Sprintf("uid-%d", s.uid)
	}
	cache, err := cachemount.AcquireMounted(ctx, s.config.CacheRoot, scope, spec.CacheMounts, func(path string) (string, error) {
		r, err := guest.Call(ctx, rpc.Request{Op: rpc.OpCacheDigest, Path: path})
		return string(r.Data), err
	})
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, cache.Close()) }()
	key, err := id.New()
	if err != nil {
		return result, err
	}
	s.machine.cacheSeq++
	limit := min(int64(s.task.Disk)<<30, cache.EntryBytes)
	var mounts []rpc.GuestCache
	defer func() {
		if e := s.machine.deleteGuestCaches(context.WithoutCancel(ctx), mounts); e != nil {
			slog.Warn("guest cache cleanup pending", "task", s.task.ID, "error", e)
		}
	}()
	for _, e := range cache.Entries {
		m := rpc.GuestCache{Lease: key, Tool: e.Tool, ReadOnly: e.Mode == "readonly", Seq: s.machine.cacheSeq}
		mounts = append(mounts, m)
		if err = uploadCache(ctx, guest, m, e.Dir, limit); err != nil {
			return result, err
		}
	}
	if result, err = run(rpc.WithGuestCaches(ctx, mounts)); err != nil || result.ExitCode != 0 || result.TimedOut {
		return result, err
	}
	if err = cache.CheckLockfiles(); err != nil {
		return result, err
	}
	for i, e := range cache.Entries {
		if e.Mode == "locked" {
			if err = downloadCache(ctx, guest, mounts[i], e.Dir, limit); err != nil {
				return result, err
			}
		}
	}
	return result, cache.Publish()
}

func (m *machine) deleteGuestCaches(ctx context.Context, mounts []rpc.GuestCache) error {
	if len(mounts) == 0 {
		return nil
	}
	clean, cancel := context.WithTimeout(ctx, toolDrainTimeout+10*time.Second)
	defer cancel()
	go func() {
		select {
		case <-m.done:
			cancel()
		case <-clean.Done():
		}
	}()
	errs := make([]error, len(mounts))
	var wg sync.WaitGroup
	for i, mount := range mounts {
		wg.Go(func() {
			body, err := m.guest.CacheTransfer(clean, http.MethodDelete, mount, 0, nil)
			if err == nil {
				err = body.Close()
			}
			if err != nil {
				errs[i] = fmt.Errorf("delete %s/%s: %w", mount.Lease, mount.Tool, err)
			}
		})
	}
	wg.Wait()
	m.pendingDeletes = nil
	for i, err := range errs {
		if err != nil {
			m.pendingDeletes = append(m.pendingDeletes, mounts[i])
		}
	}
	return errors.Join(errs...)
}

func uploadCache(ctx context.Context, c *rpc.Client, m rpc.GuestCache, dir string, limit int64) error {
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := filetree.PackLimited(w, dir, cachemount.Format, nil, limit)
		w.CloseWithError(err)
		done <- err
	}()
	res, err := c.CacheTransfer(ctx, http.MethodPut, m, limit, r)
	r.CloseWithError(err)
	if res != nil {
		err = errors.Join(err, res.Close())
	}
	return errors.Join(err, <-done)
}

func downloadCache(ctx context.Context, c *rpc.Client, m rpc.GuestCache, dir string, limit int64) error {
	res, err := c.CacheTransfer(ctx, http.MethodGet, m, limit, nil)
	if err != nil {
		return err
	}
	defer res.Close()
	if err = seq(func() error { return filetree.RemoveTree(dir) }, func() error { return os.Mkdir(dir, 0700) }); err != nil {
		return err
	}
	return filetree.UnpackLimited(res, dir, cachemount.Format, limit)
}

func (s *supervisor) runCacheStage(ctx context.Context, c rpc.StageCommand, out, stderr io.Writer) (int, error) {
	r, err := s.withCaches(ctx, func(ctx context.Context) (rpc.Result, error) {
		code, e := s.machine.guest.Stage().Run(ctx, c, "", out, stderr)
		return rpc.Result{ExitCode: code}, e
	})
	return r.ExitCode, err
}

func (b *Backend) BindWarm(ctx context.Context, s driver.Spec) error {
	s.Driver = cmp.Or(s.Driver, b.Name())
	if err := seq(
		func() error { return driver.ApplyPolicy(&s) },
		func() error { return driver.Validate(driver.MicroVM, b.Capabilities(), s) },
		func() error { return egress.CheckCredentials(s.Policy, s.Tenant, s.Owner) },
	); err != nil {
		return err
	}
	store, t, err := b.Config.Find(s.ID)
	if err != nil {
		return err
	}
	defer store.Close()
	if !t.ClusterManaged || t.Spec == nil {
		return errors.New("warm disk is not cluster managed")
	}
	if t.Binding {
		return errors.New("warm member is being consumed")
	}
	bound := reflect.DeepEqual(*t.Spec, s)
	if !bound && !reflect.DeepEqual(*t.Spec, s.WarmSource()) {
		return errors.New("warm disk assignment mismatch")
	}
	if t.State == taskstate.Running {
		if bound {
			return nil
		}
		if s.Policy == nil || len(s.Policy.Secrets) == 0 {
			raw, err := json.Marshal(s)
			if err != nil {
				return err
			}
			_, err = controlClient(s.ID).Call(ctx, rpc.Request{Op: opBindWarm, Data: raw})
			return err
		}
		if err = StopContext(ctx, s.ID); err != nil {
			return err
		}
	}
	disk, lease, err := store.claim(s.ID)
	if err != nil {
		return err
	}
	if disk.Spec == nil || (!reflect.DeepEqual(*disk.Spec, s) && !reflect.DeepEqual(*disk.Spec, s.WarmSource())) {
		lease.Close()
		return errors.New("warm disk assignment changed")
	}
	disk.Binding, disk.Spec, disk.Workspace = true, &s, s.Workspace
	if err = errors.Join(save(store.task(s.ID), disk), lease.Close()); err != nil {
		return err
	}
	if b.Config.launch == nil {
		return errors.New("supervisor launcher is required")
	}
	return b.Config.launch(disk.Storage, s.ID, 0)
}

func (s *supervisor) bindTools(req bindingRequest, old *toolServer, stops <-chan chan error) (*toolServer, error) {
	ctx, cancel := context.WithTimeout(req.ctx, toolDrainTimeout)
	defer cancel()
	old.stopAccepting()
	s.task.Spec, s.task.Workspace, s.task.Binding = &req.spec, req.spec.Workspace, true
	if err := save(s.store.task(s.task.ID), s.task); err != nil {
		return nil, err
	}
	target := *s
	type imported struct {
		revisions snapshot.Backend
		err       error
	}
	ready, finished := make(chan imported, 1), make(chan struct{})
	defer func() { cancel(); <-finished }()
	go func() {
		defer close(finished)
		if err := old.drainContext(ctx); err != nil {
			ready <- imported{err: err}
			return
		}
		old.close()
		if err := old.retireProcesses(ctx, s.machine.guest); err != nil {
			ready <- imported{err: err}
			return
		}
		revisions, err := target.prepareWorkspace(ctx)
		ready <- imported{revisions, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case s.reply = <-stops:
		return nil, errors.New("VM stopping")
	case <-s.machine.done:
		return nil, errors.New("VM exited during binding")
	case result := <-ready:
		if err := errors.Join(result.err, ctx.Err()); err != nil {
			return nil, err
		}
		fresh, err := target.listenTools(result.revisions)
		if err != nil {
			return nil, err
		}
		s.task.Binding = false
		if err := save(s.store.task(s.task.ID), s.task); err != nil {
			s.task.Binding = true
			fresh.close()
			return nil, err
		}
		return fresh, nil
	}
}

func claimAdmin(stop rpc.Handler, bind chan<- bindingRequest, closing <-chan struct{}) rpc.Handler {
	return func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
		if r.Op != opBindWarm {
			return stop(ctx, r)
		}
		var spec driver.Spec
		if err := json.Unmarshal(r.Data, &spec); err != nil {
			return rpc.Result{}, err
		}
		req := bindingRequest{ctx: ctx, spec: spec, reply: make(chan error, 1)}
		err, cerr := sendControl(ctx, closing, bind, req, req.reply, errors.New("VM stopping"))
		if cerr != nil {
			return rpc.Result{}, cerr
		}
		return rpc.Result{}, err
	}
}
