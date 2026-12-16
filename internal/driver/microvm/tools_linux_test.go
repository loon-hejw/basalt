package microvm

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

func TestLocalCachedExecSerializesWrites(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	digest := make(chan struct{})
	calls := make(chan string, 2)
	guest := rpc.Serve(l, func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
		if r.Op == rpc.OpCacheDigest {
			close(digest)
			<-ctx.Done()
			return rpc.Result{}, ctx.Err()
		}
		calls <- r.Op
		return rpc.Result{}, nil
	}, nil)
	defer guest.Close()
	s := supervisor{task: Task{Spec: &driver.Spec{CacheProject: "project", CacheMounts: []cachemount.Mount{{Tool: "pip", Mode: "locked", Lockfile: "lock"}}}}}
	s.machine = &machine{install: true, mutations: make(chan struct{}, 1), guest: rpc.NewClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", l.Addr().String())
	})}
	handle := s.toolHandler(nil, true)
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	execDone := make(chan error, 1)
	go func() { _, err := handle(run, rpc.Request{Op: rpc.OpExec, Args: []string{"true"}}); execDone <- err }()
	select {
	case <-digest:
	case <-ctx.Done():
		t.Fatal("cached execution did not reach the guest")
	}
	installDone := make(chan error, 1)
	go func() {
		_, err := s.machine.installPackages(ctx, rpc.Request{Op: rpc.OpInstall, Args: []string{"make"}})
		installDone <- err
	}()
	writeDone := make(chan error, 1)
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
	if err := <-writeDone; err != nil {
		t.Fatal(err)
	}
	if err := <-installDone; err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 {
		t.Fatal("queued write or install did not reach the guest")
	}
}

func TestGuestCacheCleanupRetriesOnlyFailedMounts(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	arrived := make(chan string, 3)
	resume := make(chan struct{})
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(rpc.GuestCacheSeqHeader); got != "7" {
			t.Errorf("DELETE sequence %q, want 7", got)
		}
		arrived <- filepath.Base(r.URL.Path)
		<-resume
		if strings.HasSuffix(r.URL.Path, "/npm") {
			http.Error(w, "still draining", http.StatusConflict)
		}
	})
	srv := &http.Server{Handler: mux}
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
	_, err = s.withCaches(ctx, func(context.Context) (rpc.Result, error) {
		t.Fatal("execution crossed outstanding cleanup")
		return rpc.Result{}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "previous guest cache checkout") || <-arrived != "npm" {
		t.Fatal(err)
	}
}

func TestStopRequestsShareRetirementResult(t *testing.T) {
	stops := make(chan chan error)
	closing := make(chan struct{})
	stop := stopHandler(stops, closing)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 2)
	for range 2 {
		go func() { _, err := stop(ctx, rpc.Request{Op: rpc.OpStop}); done <- err }()
	}
	var reply chan error
	select {
	case reply = <-stops:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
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
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tools := new(toolServer)
	entered, exited := make(chan struct{}), make(chan struct{})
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
	complete := make(chan struct{})
	go func() { defer close(complete); client.Call(t.Context(), rpc.Request{Op: rpc.OpHealth}) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("tool did not start")
	}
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
	if err := m.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { m.waitErr = m.cmd.Wait(); close(m.done) }()
	deleting := make(chan struct{})
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(deleting)
		<-r.Context().Done()
	}))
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
	select {
	case <-deleting:
	case <-ctx.Done():
		t.Fatal("cache cleanup did not start")
	}
	reader, ready, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	store := &Store{path: t.TempDir()}
	s := &supervisor{machine: m, local: t.TempDir(), ready: ready}
	const id = "123456789abcdef012345678"
	dir := store.task(id)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := save(dir, Task{ID: id, State: taskstate.Stopped}); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Create(filepath.Join(dir, "writer.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	served := make(chan error, 1)
	go func() {
		err := s.withWriter(store, id, func() error { return s.serveTools(tools, 25*time.Millisecond) })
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
	_, err = rpc.Local(filepath.Join(s.local, "control.sock")).Call(ctx, rpc.Request{Op: rpc.OpStop})
	if err == nil || !strings.Contains(err.Error(), "drain tools") {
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
	const id = "123456789abcdef012345678"
	store := &Store{path: t.TempDir()}
	var err error
	store.dir, err = os.Open(store.path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	dir := store.task(id)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	lease, err := os.Create(filepath.Join(dir, "writer.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	target := driver.Spec{ID: id, Tenant: "tenant-a", Owner: "owner", Workspace: &workspace.Ref{Tenant: "tenant-a", Owner: "owner", Name: "project"}}
	source := target.WarmSource()
	s := supervisor{store: store, local: t.TempDir(), task: Task{ID: id, Spec: &source, State: "running", ClusterManaged: true}}
	if err = save(dir, s.task); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	prepared := make(chan struct{}, 1)
	guest := rpc.Serve(listener, func(_ context.Context, r rpc.Request) (rpc.Result, error) {
		task, err := store.load(id)
		if err != nil {
			return rpc.Result{}, err
		}
		if r.Op != rpc.OpWorkspacePrepare || !task.Binding || task.Spec == nil || task.Spec.Tenant != target.Tenant {
			return rpc.Result{}, errors.New("workspace reached before durable reservation")
		}
		prepared <- struct{}{}
		return rpc.Result{Stdout: "ready"}, nil
	}, nil)
	defer guest.Close()
	s.machine = &machine{guest: rpc.NewClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
	})}
	if err := os.Mkdir(filepath.Join(s.local, "tools.sock"), 0700); err != nil {
		t.Fatal(err)
	}
	old := &toolServer{server: &http.Server{}}
	fresh, err := s.bindTools(bindingRequest{ctx: t.Context(), spec: target}, old, nil)
	if err == nil || fresh != nil || !old.closed {
		t.Fatalf("listener failure left claim available: %v", err)
	}
	select {
	case <-prepared:
	default:
		t.Fatal("guest workspace was never prepared")
	}
	branch, err := branchLock(t.Context(), dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.retire(t.Context(), id, lease, branch); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{dir, filepath.Join(store.path, ".removed-"+id)} {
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
			if err := os.Mkdir(st.task(key), 0700); err != nil {
				t.Fatal(err)
			}
			target := driver.Spec{ID: key, Tenant: "tenant", Owner: "owner", Workspace: &workspace.Ref{Tenant: "tenant", Owner: "owner", Name: "project"}}
			source := target.WarmSource()
			entered, left := make(chan struct{}), make(chan struct{})
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := rpc.Serve(l, func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
				close(entered)
				<-ctx.Done()
				close(left)
				return rpc.Result{}, ctx.Err()
			}, nil)
			defer srv.Close()
			exited := make(chan struct{})
			m := &machine{done: exited, guest: rpc.NewClient(func(ctx context.Context) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", l.Addr().String())
			})}
			s := &supervisor{store: st, task: Task{ID: key, Spec: &source, ClusterManaged: true}, machine: m}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			stops := make(chan chan error, 1)
			reply := make(chan error, 1)
			go func() {
				_, e := s.bindTools(bindingRequest{ctx: ctx, spec: target}, &toolServer{server: &http.Server{}}, stops)
				done <- e
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("import never started")
			}
			switch cause {
			case "stop":
				stops <- reply
			case "exit":
				close(exited)
			case "cancel":
				cancel()
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("interrupted import succeeded")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("import did not stop")
			}
			select {
			case <-left:
			case <-time.After(2 * time.Second):
				t.Fatal("guest import still active")
			}
			if (s.reply == reply) != (cause == "stop") {
				t.Fatal("stop response ownership")
			}
			disk, err := st.load(key)
			if err != nil || !disk.Binding || disk.Spec.Tenant != target.Tenant {
				t.Fatal("interrupted assignment was reusable", err)
			}
		})
	}
}
