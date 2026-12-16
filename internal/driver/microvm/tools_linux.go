package microvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/procman"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/snapshot"
)

// Close cancels HTTP connections before their handlers finish. Track admitted
// handlers so the supervisor can keep its writer lock until their disk I/O ends.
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

func (t *toolServer) close() {
	t.stopAccepting()
	_ = t.server.Close()
	t.active.Wait()
}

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
			tools.mu.Lock()
			if tools.closed {
				tools.mu.Unlock()
				http.Error(w, "task is stopping", 409)
				return
			}
			tools.active.Add(1)
			tools.mu.Unlock()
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
	if err = revisions.CheckConditions(ctx); err != nil {
		return nil, err
	}
	if s.machine.restore != nil {
		return revisions, nil
	}
	guest := s.machine.guest
	state, err := guest.Call(ctx, rpc.Request{Op: rpc.OpWorkspacePrepare})
	if err != nil {
		return nil, fmt.Errorf("prepare workspace (requires a workspace-capable guest template): %w", err)
	}
	if state.Stdout == "new" {
		_, err = rpc.UpdateWorkspace(ctx, revisions, guest, rpc.Request{Op: rpc.WorkspaceSync})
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
	if err := rpc.ValidatePackages(r.Args); err != nil {
		return rpc.Result{}, err
	}
	if err := m.lockMutation(ctx); err != nil {
		return rpc.Result{}, err
	}
	defer m.unlockMutation()
	return m.guest.Call(ctx, rpc.Request{Op: rpc.OpInstall, Args: r.Args})
}

func (s *supervisor) toolHandler(revisions snapshot.Backend, hasCaches bool) rpc.Handler {
	var calls sync.RWMutex
	enabled := s.task.Workspace != nil
	managed := s.task.ClusterManaged
	guest := s.machine.guest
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

// processSpec applies the immutable session settings to all workload starts.
func (s *supervisor) processSpec(r *rpc.Request) error {
	if spec := s.task.Spec; spec != nil {
		r.Env = append(append([]string(nil), spec.Env...), r.Env...)
		if r.WorkingDir == "" {
			r.WorkingDir = spec.WorkingDir
		}
		return spec.Policy.CheckEnv(r.Env)
	}
	return nil
}

// Retain checkout ownership once a handle has been returned. Control requests
// bypass the mutation lock so a caller can stop a process that holds a lease.
func (s *supervisor) startCachedProcess(ctx, lifetime context.Context, tools *toolServer, r rpc.Request) (rpc.Result, error) {
	if err := r.ValidateTool(); err != nil {
		return rpc.Result{}, err
	}
	if err := s.processSpec(&r); err != nil {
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
		defer func() {
			tools.mu.Lock()
			tools.cachedProcesses--
			tools.mu.Unlock()
		}()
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
		completion.done = true
		completion.err = err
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

// Expose the exit only after the host has published or discarded the checkout.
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
				p.State = "running"
				p.ExitCode = nil
				p.Signal = ""
			} else if c.err != nil {
				p.Error = c.err.Error()
				if p.ExitCode == nil || *p.ExitCode == 0 {
					code := 1
					p.ExitCode = &code
				}
				p.State = "exited"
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
	_, err := guest.Call(ctx, rpc.Request{Op: rpc.OpProcessReset})
	if errors.Is(err, rpc.ErrUnknownTool) {
		return nil
	}
	return err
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
