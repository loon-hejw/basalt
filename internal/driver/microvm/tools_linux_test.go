package microvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

func testGuest(t *testing.T, handler rpc.Handler, cache http.Handler) *rpc.Client {
	t.Helper()
	l := check(net.Listen("tcp", "127.0.0.1:0"))(t)
	srv := rpc.NewServer(handler, nil)
	if cache != nil {
		srv.Handler = rpc.WithGuestCacheRoutes(srv.Handler, cache)
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return rpc.NewClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", l.Addr().String())
	})
}

func waitChan[T any](t *testing.T, ctx context.Context, ch <-chan T, msg string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatalf("%s: %v", msg, ctx.Err())
		var zero T
		return zero
	}
}

func makeTestTask(t *testing.T, store *Store, key string, task Task) string {
	t.Helper()
	dir := store.task(key)
	must(t, os.Mkdir(dir, 0700))
	must(t, os.WriteFile(filepath.Join(dir, "writer.lock"), nil, 0600))
	must(t, save(dir, task))
	return dir
}

func TestLocalCachedExecSerializesWrites(t *testing.T) {
	digest, calls := make(chan struct{}), make(chan string, 2)
	guest := testGuest(t, func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
		if r.Op == rpc.OpCacheDigest {
			close(digest)
			<-ctx.Done()
			return rpc.Result{}, ctx.Err()
		}
		calls <- r.Op
		return rpc.Result{}, nil
	}, nil)
	s := supervisor{
		task:    Task{Spec: &driver.Spec{CacheProject: "project", CacheMounts: []cachemount.Mount{{Tool: "pip", Mode: "locked", Lockfile: "lock"}}}},
		machine: &machine{install: true, mutations: make(chan struct{}, 1), guest: guest},
	}
	handle := s.toolHandler(nil, true)
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	execDone, installDone, writeDone := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	go func() { _, err := handle(run, rpc.Request{Op: rpc.OpExec, Args: []string{"true"}}); execDone <- err }()
	waitChan(t, ctx, digest, "cached execution did not reach the guest")
	go func() { _, err := s.machine.installPackages(ctx, rpc.Request{Op: rpc.OpInstall, Args: []string{"make"}}); installDone <- err }()
	go func() { _, err := handle(ctx, rpc.Request{Op: rpc.OpWrite, Path: "lock"}); writeDone <- err }()
	select {
	case op := <-calls:
		t.Fatalf("%s crossed a running cached execution", op)
	case <-time.After(35 * time.Millisecond):
	}
	cancel()
	if err := <-execDone; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	must(t, <-writeDone)
	must(t, <-installDone)
	if len(calls) != 2 {
		t.Fatal("queued write or install did not reach the guest")
	}
}

func TestGuestCacheCleanupRetriesOnlyFailedMounts(t *testing.T) {
	l := check(net.Listen("tcp", "127.0.0.1:0"))(t)
	arrived, resume := make(chan string, 3), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(rpc.GuestCacheSeqHeader); got != "7" {
			t.Errorf("DELETE sequence %q, want 7", got)
		}
		arrived <- filepath.Base(r.URL.Path)
		<-resume
		if strings.HasSuffix(r.URL.Path, "/npm") {
			http.Error(w, "still draining", http.StatusConflict)
		}
	})}
	go srv.Serve(l)
	defer srv.Close()
	m := &machine{guest: rpc.NewClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", l.Addr().String())
	})}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	mounts := []rpc.GuestCache{{Lease: "123456789abcdef012345678", Tool: "pip", Seq: 7}, {Lease: "123456789abcdef012345678", Tool: "npm", Seq: 7}}
	done := make(chan error, 1)
	go func() { done <- m.deleteGuestCaches(ctx, mounts) }()
	for range mounts {
		select {
		case <-arrived:
		case <-ctx.Done():
			close(resume)
			t.Fatal("one DELETE blocked its sibling")
		}
	}
	close(resume)
	if err := <-done; err == nil || len(m.pendingDeletes) != 1 || m.pendingDeletes[0] != mounts[1] {
		t.Fatalf("cleanup: %v, pending %+v", err, m.pendingDeletes)
	}
	s := supervisor{machine: m, task: Task{Spec: &driver.Spec{CacheMounts: []cachemount.Mount{{Tool: "pip"}}}}}
	_, err := s.withCaches(ctx, func(context.Context) (rpc.Result, error) { t.Fatal("execution crossed outstanding cleanup"); return rpc.Result{}, nil })
	if err == nil || !strings.Contains(err.Error(), "previous guest cache checkout") || <-arrived != "npm" {
		t.Fatal(err)
	}
}

func TestStopRequestsShareRetirementResult(t *testing.T) {
	stops, closing := make(chan chan error), make(chan struct{})
	stop := stopHandler(stops, closing)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 2)
	for range 2 {
		go func() { _, err := stop(ctx, rpc.Request{Op: rpc.OpStop}); done <- err }()
	}
	reply := waitChan(t, ctx, stops, "stop not delivered")
	close(closing)
	outcome := errors.New("retirement failed")
	reply <- outcome
	for range 2 {
		if err := <-done; !errors.Is(err, outcome) {
			t.Fatalf("concurrent Stop: %v", err)
		}
	}
}

func TestToolDrainCancelsOnlyAfterDeadline(t *testing.T) {
	l := check(net.Listen("tcp", "127.0.0.1:0"))(t)
	tools, entered, exited, complete := new(toolServer), make(chan struct{}), make(chan struct{}), make(chan struct{})
	tools.server = rpc.Serve(l, tools.handler(func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
		close(entered)
		defer close(exited)
		<-ctx.Done()
		return rpc.Result{}, ctx.Err()
	}), nil)
	defer tools.close()
	client := rpc.NewClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", l.Addr().String())
	})
	go func() { defer close(complete); client.Call(t.Context(), rpc.Request{Op: rpc.OpHealth}) }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	waitChan(t, ctx, entered, "tool did not start")
	if err := tools.drain(20 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain: %v", err)
	}
	tools.close()
	select {
	case <-exited:
	default:
		t.Fatal("tool still running after close")
	}
	<-complete
}

func TestStopReapsMachineBeforeWaitingForCacheDelete(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("supervisor control socket is root-owned")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	m := newMachine("test", VMPaths{})
	m.cmd = exec.Command("sleep", "60")
	must(t, m.cmd.Start())
	go func() { m.waitErr = m.cmd.Wait(); close(m.done) }()
	deleting := make(chan struct{})
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(deleting); <-r.Context().Done() }))
	defer guest.Close()
	defer m.kill()
	m.guest = rpc.NewClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", guest.Listener.Addr().String())
	})
	tools := &toolServer{server: &http.Server{}}
	tools.admit()
	go func() {
		defer tools.active.Done()
		_ = m.deleteGuestCaches(context.Background(), []rpc.GuestCache{{Lease: "123456789abcdef012345678", Tool: "pip", Seq: 1}})
	}()
	waitChan(t, ctx, deleting, "cache cleanup did not start")
	reader, ready, err := os.Pipe()
	must(t, err)
	defer reader.Close()
	store := &Store{path: t.TempDir()}
	s := &supervisor{machine: m, local: t.TempDir(), ready: ready}
	const key = "123456789abcdef012345678"
	dir := makeTestTask(t, store, key, Task{ID: key, State: taskstate.Stopped})
	lock := check(os.OpenFile(filepath.Join(dir, "writer.lock"), os.O_RDWR, 0))(t)
	defer lock.Close()
	served := make(chan error, 1)
	go func() {
		err := s.withWriter(store, key, func() error { return s.serveTools(tools, 25*time.Millisecond) })
		if s.reply != nil {
			s.reply <- err
		}
		served <- err
	}()
	end, _ := ctx.Deadline()
	reader.SetReadDeadline(end)
	var status string
	if err := json.NewDecoder(reader).Decode(&status); err != nil || status != "" {
		t.Fatalf("supervisor readiness %q: %v", status, err)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("expected writer lock during service, got %v", err)
	}
	if _, err = rpc.Local(filepath.Join(s.local, "control.sock")).Call(ctx, rpc.Request{Op: rpc.OpStop}); err == nil || !strings.Contains(err.Error(), "drain tools") {
		t.Fatalf("stop returned %v", err)
	}
	if err := <-served; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("serve: %v", err)
	}
	defer s.admin.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatalf("stop retained the writer lock: %v", err)
	}
	select {
	case <-m.done:
	default:
		t.Fatal("stop returned with the machine still running")
	}
}

func TestWarmBindingListenerFailureRetiresPreparedWorkspace(t *testing.T) {
	const key = "123456789abcdef012345678"
	store := &Store{path: t.TempDir()}
	store.dir = check(os.Open(store.path))(t)
	defer store.Close()
	target := driver.Spec{ID: key, Tenant: "tenant-a", Owner: "owner", Workspace: &workspace.Ref{Tenant: "tenant-a", Owner: "owner", Name: "project"}}
	source := target.WarmSource()
	s := supervisor{store: store, local: t.TempDir(), task: Task{ID: key, Spec: &source, State: "running", ClusterManaged: true}}
	dir := makeTestTask(t, store, key, s.task)
	lease := check(os.OpenFile(filepath.Join(dir, "writer.lock"), os.O_RDWR, 0))(t)
	defer lease.Close()
	prepared := make(chan struct{}, 1)
	s.machine = &machine{guest: testGuest(t, func(_ context.Context, r rpc.Request) (rpc.Result, error) {
		task, err := store.load(key)
		if err != nil {
			return rpc.Result{}, err
		}
		if r.Op != rpc.OpWorkspacePrepare || !task.Binding || task.Spec == nil || task.Spec.Tenant != target.Tenant {
			return rpc.Result{}, errors.New("workspace reached before durable reservation")
		}
		prepared <- struct{}{}
		return rpc.Result{Stdout: "ready"}, nil
	}, nil)}
	must(t, os.Mkdir(filepath.Join(s.local, "tools.sock"), 0700))
	old := &toolServer{server: &http.Server{}}
	if fresh, err := s.bindTools(bindingRequest{ctx: t.Context(), spec: target}, old, nil); err == nil || fresh != nil || !old.closed {
		t.Fatalf("listener failure left claim available: %v", err)
	}
	select {
	case <-prepared:
	default:
		t.Fatal("guest workspace was never prepared")
	}
	branch := check(branchLock(t.Context(), dir, false))(t)
	must(t, store.retire(t.Context(), key, lease, branch))
	for _, p := range []string{dir, filepath.Join(store.path, ".removed-"+key)} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retired task still present: %v", err)
		}
	}
}

func TestInterruptedWarmImportClosesPreparation(t *testing.T) {
	for _, cause := range []string{"stop", "exit", "cancel"} {
		t.Run(cause, func(t *testing.T) {
			const key = "123456789abcdef012345678"
			st := &Store{path: t.TempDir()}
			must(t, os.Mkdir(st.task(key), 0700))
			target := driver.Spec{ID: key, Tenant: "tenant", Owner: "owner", Workspace: &workspace.Ref{Tenant: "tenant", Owner: "owner", Name: "project"}}
			source := target.WarmSource()
			entered, left, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
			guest := testGuest(t, func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
				close(entered)
				<-ctx.Done()
				close(left)
				return rpc.Result{}, ctx.Err()
			}, nil)
			s := &supervisor{store: st, task: Task{ID: key, Spec: &source, ClusterManaged: true}, machine: &machine{done: exited, guest: guest}}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			done, stops, reply := make(chan error, 1), make(chan chan error, 1), make(chan error, 1)
			go func() {
				_, e := s.bindTools(bindingRequest{ctx: ctx, spec: target}, &toolServer{server: &http.Server{}}, stops)
				done <- e
			}()
			waitChan(t, ctx, entered, "import never started")
			switch cause {
			case "stop":
				stops <- reply
			case "exit":
				close(exited)
			case "cancel":
				cancel()
			}
			waitCtx, waitCancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer waitCancel()
			if waitChan(t, waitCtx, done, "import did not stop") == nil {
				t.Fatal("interrupted import succeeded")
			}
			waitChan(t, waitCtx, left, "guest import still active")
			if (s.reply == reply) != (cause == "stop") {
				t.Fatal("stop response ownership")
			}
			if disk, err := st.load(key); err != nil || !disk.Binding || disk.Spec.Tenant != target.Tenant {
				t.Fatal("interrupted assignment was reusable", err)
			}
		})
	}
}

func TestCompletedCachedExecSurvivesLostDelete(t *testing.T) {
	if os.Getenv("BASALT_TEST_CACHE_MOUNT") != "1" {
		t.Skip("requires a disposable Linux scratch mount")
	}
	t.Setenv("BASALT_CACHE_ENTRY_BYTES", "8388608")
	var deletes, executions atomic.Int32
	transfers, deleting, release, installed := make(chan string, 8), make(chan struct{}), make(chan struct{}), make(chan struct{})
	guest := testGuest(t, func(_ context.Context, r rpc.Request) (rpc.Result, error) {
		switch r.Op {
		case rpc.OpCacheDigest:
			return rpc.Result{Data: []byte(strings.Repeat("0", 64))}, nil
		case rpc.OpExec:
			executions.Add(1)
			return rpc.Result{Stdout: "completed"}, nil
		case rpc.OpInstall:
			close(installed)
			return rpc.Result{}, nil
		}
		return rpc.Result{}, fmt.Errorf("unexpected operation %s", r.Op)
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		transfers <- r.Method + " " + r.Header.Get(rpc.GuestCacheSeqHeader)
		switch r.Method {
		case http.MethodPut:
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
		case http.MethodDelete:
			if deletes.Add(1) == 1 {
				close(deleting)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				http.Error(w, "lost receipt", http.StatusServiceUnavailable)
				return
			}
		default:
			t.Errorf("unexpected transfer %s", r.Method)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	m := newMachine("test", VMPaths{})
	m.guest, m.install = guest, true
	s := supervisor{machine: m, config: Config{CacheRoot: t.TempDir()}, task: Task{Disk: 1, Spec: &driver.Spec{CacheProject: "local", CacheMounts: []cachemount.Mount{{Tool: "pip", Mode: "readonly", Lockfile: "lock"}}}}}
	execute := s.toolHandler(nil, true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	request := rpc.Request{Op: rpc.OpExec, Args: []string{"true"}}
	finished, installDone := make(chan error, 1), make(chan error, 1)
	go func() {
		res, err := execute(ctx, request)
		if err == nil && (res.ExitCode != 0 || res.Stdout != "completed") {
			err = fmt.Errorf("lost execution result: %+v", res)
		}
		finished <- err
	}()
	select {
	case <-deleting:
	case err := <-finished:
		t.Fatalf("exec finished before cleanup: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	go func() { _, err := m.installPackages(ctx, rpc.Request{Op: rpc.OpInstall, Args: []string{"make"}}); installDone <- err }()
	select {
	case <-installed:
		t.Error("install overtook DELETE")
	case <-time.After(40 * time.Millisecond):
	}
	close(release)
	must(t, <-finished)
	must(t, <-installDone)
	if len(m.pendingDeletes) != 1 || executions.Load() != 1 {
		t.Fatal("lost pending cleanup or replayed command")
	}
	check(execute(ctx, request))(t)
	if len(m.pendingDeletes) != 0 || deletes.Load() != 3 || executions.Load() != 2 {
		t.Fatal("next checkout did not retire the previous lease")
	}
	close(transfers)
	var got []string
	for tr := range transfers {
		got = append(got, tr)
	}
	if strings.Join(got, ", ") != "PUT 1, DELETE 1, DELETE 1, PUT 2, DELETE 2" {
		t.Fatalf("checkout and retry sequences: %v", got)
	}
}

func TestBackgroundCacheSurvivesDetachAndDrains(t *testing.T) {
	if os.Getenv("BASALT_TEST_CACHE_MOUNT") != "1" {
		t.Skip("requires a disposable Linux scratch mount")
	}
	t.Setenv("BASALT_CACHE_ENTRY_BYTES", "8388608")
	for _, cancelProcess := range []bool{false, true} {
		name := "signal"
		if cancelProcess {
			name = "stop"
		}
		t.Run(name, func(t *testing.T) {
			key := strings.Repeat("a", 24)
			var exited atomic.Bool
			var deleted atomic.Int32
			guest := testGuest(t, func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
				info := rpc.ProcessInfo{ID: key, State: "running"}
				if exited.Load() {
					v := 143
					info.State, info.ExitCode = "exited", &v
				}
				var value any
				switch r.Op {
				case rpc.OpCacheDigest:
					return rpc.Result{Data: []byte(strings.Repeat("0", 64))}, nil
				case rpc.OpProcessStart:
					if len(rpc.GuestCaches(ctx)) != 1 {
						return rpc.Result{}, fmt.Errorf("missing guest cache")
					}
					value = info
				case rpc.OpProcessSignal:
					exited.Store(true)
					value = info
				case rpc.OpProcessList:
					value = []rpc.ProcessInfo{info}
				default:
					return rpc.Result{}, rpc.ErrUnknownTool
				}
				data, err := json.Marshal(value)
				return rpc.Result{Data: data}, err
			}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deleted.Add(1)
				} else if r.Method == http.MethodPut {
					_, _ = io.Copy(io.Discard, r.Body)
				} else {
					t.Errorf("unexpected transfer: %s", r.Method)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			m := newMachine(key, VMPaths{})
			m.guest = guest
			s := supervisor{machine: m, config: Config{CacheRoot: t.TempDir()}, task: Task{Disk: 1, Spec: &driver.Spec{CacheProject: "test", CacheMounts: []cachemount.Mount{{Tool: "pip", Mode: "readonly", Lockfile: "lock"}}}}}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			lifetime, retire := context.WithCancel(ctx)
			defer retire()
			tools := &toolServer{cancel: retire, completions: make(map[string]*cacheCompletion)}
			client, disconnect := context.WithCancel(ctx)
			check(s.startCachedProcess(client, lifetime, tools, rpc.Request{Op: rpc.OpProcessStart, Args: []string{"sleeper"}}))(t)
			disconnect()
			if deleted.Load() != 0 {
				t.Fatal("detaching released the checkout")
			}
			if cancelProcess {
				tools.stopAccepting()
			} else {
				check(s.toolHandler(nil, true)(ctx, rpc.Request{Op: rpc.OpProcessSignal, ProcessID: key, Signal: "TERM"}))(t)
			}
			finished := make(chan struct{})
			go func() { tools.active.Wait(); close(finished) }()
			waitChan(t, ctx, finished, "checkout never drained")
			if !exited.Load() || deleted.Load() != 1 {
				t.Fatal("cleanup:", exited.Load(), deleted.Load())
			}
			must(t, m.lockMutation(ctx))
			m.unlockMutation()
		})
	}
}
