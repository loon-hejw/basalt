package microvm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
)

func TestCompletedCachedExecSurvivesLostDelete(t *testing.T) {
	if os.Getenv("BASALT_TEST_CACHE_MOUNT") != "1" {
		t.Skip("requires a disposable Linux scratch mount")
	}
	t.Setenv("BASALT_CACHE_ENTRY_BYTES", "8388608")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var deletes, executions atomic.Int32
	transfers := make(chan string, 8)
	deleting, release := make(chan struct{}), make(chan struct{})
	installed := make(chan struct{})
	srv := rpc.NewServer(func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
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
	}, nil)
	srv.Handler = rpc.WithGuestCacheRoutes(srv.Handler, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	go srv.Serve(l)
	defer srv.Close()
	m := newMachine("test", VMPaths{})
	m.guest = rpc.NewClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", l.Addr().String())
	})
	m.install = true
	s := supervisor{machine: m, config: Config{CacheRoot: t.TempDir()}, task: Task{Disk: 1, Spec: &driver.Spec{CacheProject: "local", CacheMounts: []cachemount.Mount{{Tool: "pip", Mode: "readonly", Lockfile: "lock"}}}}}
	execute := s.toolHandler(nil, true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	request := rpc.Request{Op: rpc.OpExec, Args: []string{"true"}}
	finished := make(chan error, 1)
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
	installDone := make(chan error, 1)
	go func() {
		_, err := m.installPackages(ctx, rpc.Request{Op: rpc.OpInstall, Args: []string{"make"}})
		installDone <- err
	}()
	select {
	case <-installed:
		t.Error("install overtook DELETE")
	case <-time.After(40 * time.Millisecond):
	}
	close(release)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if err := <-installDone; err != nil {
		t.Fatal(err)
	}
	if len(m.pendingDeletes) != 1 || executions.Load() != 1 {
		t.Fatal("lost pending cleanup or replayed command")
	}
	if _, err := execute(ctx, request); err != nil {
		t.Fatal(err)
	}
	if len(m.pendingDeletes) != 0 || deletes.Load() != 3 || executions.Load() != 2 {
		t.Fatal("next checkout did not retire the previous lease")
	}
	close(transfers)
	var got []string
	for transfer := range transfers {
		got = append(got, transfer)
	}
	if strings.Join(got, ", ") != "PUT 1, DELETE 1, DELETE 1, PUT 2, DELETE 2" {
		t.Fatalf("checkout and retry sequences: %v", got)
	}
}

// Exercise the background checkout; a detached tool must stay controllable while
// it owns the machine mutation lock, and its exit includes host-side cleanup.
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
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var exited atomic.Bool
			var deleted atomic.Int32
			server := rpc.NewServer(func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
				info := rpc.ProcessInfo{ID: key, State: "running"}
				if exited.Load() {
					v := 143
					info.State = "exited"
					info.ExitCode = &v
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
			}, nil)
			server.Handler = rpc.WithGuestCacheRoutes(server.Handler, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deleted.Add(1)
				} else if r.Method == http.MethodPut {
					_, _ = io.Copy(io.Discard, r.Body)
				} else {
					t.Errorf("unexpected transfer: %s", r.Method)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			go server.Serve(l)
			defer server.Close()
			m := newMachine(key, VMPaths{})
			m.guest = rpc.NewClient(func(ctx context.Context) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", l.Addr().String())
			})
			s := supervisor{machine: m, config: Config{CacheRoot: t.TempDir()}, task: Task{Disk: 1, Spec: &driver.Spec{CacheProject: "test", CacheMounts: []cachemount.Mount{{Tool: "pip", Mode: "readonly", Lockfile: "lock"}}}}}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			lifetime, retire := context.WithCancel(ctx)
			defer retire()
			tools := &toolServer{cancel: retire, completions: make(map[string]*cacheCompletion)}
			client, disconnect := context.WithCancel(ctx)
			_, err = s.startCachedProcess(client, lifetime, tools, rpc.Request{Op: rpc.OpProcessStart, Args: []string{"sleeper"}})
			disconnect()
			if err != nil {
				t.Fatal(err)
			}
			if deleted.Load() != 0 {
				t.Fatal("detaching released the checkout")
			}
			if cancelProcess {
				tools.stopAccepting()
			} else {
				_, err = s.toolHandler(nil, true)(ctx, rpc.Request{Op: rpc.OpProcessSignal, ProcessID: key, Signal: "TERM"})
				if err != nil {
					t.Fatal(err)
				}
			}
			finished := make(chan struct{})
			go func() { tools.active.Wait(); close(finished) }()
			select {
			case <-finished:
			case <-ctx.Done():
				t.Fatal("checkout never drained")
			}
			if !exited.Load() || deleted.Load() != 1 {
				t.Fatal("cleanup:", exited.Load(), deleted.Load())
			}
			if err = m.lockMutation(ctx); err != nil {
				t.Fatal(err)
			}
			m.unlockMutation()
		})
	}
}
