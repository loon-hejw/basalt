package session

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container/isolation"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	var err error
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case ProcessCommand:
			err = RunProcessSupervisor(os.Args[2], os.Args[3], os.Args[4])
		case isolation.Command:
			err = isolation.Init()
		case isolation.CacheMountCommand:
			err = isolation.CacheMountInit()
		case isolation.ProcessCommand:
			err = isolation.ProcessInit()
		case "tty-fixture":
			size, _ := unix.IoctlGetWinsize(0, unix.TIOCGWINSZ)
			pg, _ := unix.IoctlGetInt(0, unix.TIOCGPGRP)
			fmt.Printf("ready %d %d foreground=%t\n", size.Row, size.Col, pg == unix.Getpgrp())
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			size, _ = unix.IoctlGetWinsize(0, unix.TIOCGWINSZ)
			fmt.Printf("got %s %d %d\n", strings.TrimSpace(line), size.Row, size.Col)
			os.Exit(7)
		case "server-fixture":
			l, e := net.Listen("tcp4", "127.0.0.1:18080")
			if e != nil {
				panic(e)
			}
			fmt.Println("listening")
			for {
				c, e := l.Accept()
				if e != nil {
					break
				}
				fmt.Fprintln(c, "inside")
				c.Close()
			}
		case "workspace-fixture":
			if _, e := os.Stat("/run/.basalt-workspace-source/task.json"); !errors.Is(e, os.ErrNotExist) {
				err = fmt.Errorf("private parent exposed: %v", e)
				break
			}
			var data []byte
			data, err = os.ReadFile("/workspace/from-host")
			if err == nil {
				fmt.Print(string(data))
				err = os.WriteFile("/workspace/from-process", data, 0600)
			}
		case "cache-fixture":
			path := filepath.Join(os.Getenv("GOMODCACHE"), "owned")
			if _, e := os.Stat(path); e == nil {
				fmt.Println("restored")
			}
			err = os.WriteFile(path, []byte("saved"), 0600)
		default:
			os.Exit(m.Run())
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestResidentProcesses(t *testing.T) {
	if os.Getenv("BASALT_PROCESS_E2E") != "1" {
		t.Skip("set BASALT_PROCESS_E2E=1 on a Linux namespace host with the static test binary")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	root := t.TempDir()
	m, err := OpenAt("", filepath.Join(root, "tasks"))
	if err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(root, "lower")
	if err = os.Mkdir(image, 0755); err != nil {
		t.Fatal(err)
	}
	if err = filetree.CloneFile("/proc/self/exe", filepath.Join(image, "probe")); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(filepath.Join(image, "probe"), 0755); err != nil {
		t.Fatal(err)
	}
	key, _ := id.New()
	w := &Workload{ImageRoot: image, Isolation: "userns", Spec: driver.Spec{Mode: driver.ModeSession, Tenant: "test", Owner: "owner"}}
	if err = m.CreateAssigned(ctx, key, "local", "none", nil, w); err != nil {
		t.Fatal(err)
	}
	if err = m.Lifecycle(ctx, "start", key, ""); err != nil {
		t.Fatal(err)
	}
	defer m.StopForRemoval(context.Background(), key)
	call := func(r rpc.Request) rpc.Result {
		t.Helper()
		v, e := m.Call(ctx, key, r)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	start := func(r rpc.Request) rpc.ProcessInfo {
		t.Helper()
		r.Op = rpc.OpProcessStart
		res := call(r)
		var p rpc.ProcessInfo
		if e := json.Unmarshal(res.Data, &p); e != nil {
			t.Fatal(e)
		}
		return p
	}
	wait := func(id, needle string, exited bool) rpc.ProcessPage {
		t.Helper()
		for {
			var p rpc.ProcessPage
			v := call(rpc.Request{Op: rpc.OpProcessRead, ProcessID: id})
			if e := json.Unmarshal(v.Data, &p); e != nil {
				t.Fatal(e)
			}
			var s strings.Builder
			for _, f := range p.Frames {
				s.Write(f.Data)
			}
			if strings.Contains(s.String(), needle) && (!exited || p.State == "exited") {
				return p
			}
			if p.State == "exited" {
				t.Fatalf("missing %q in %q, exited %v", needle, s.String(), *p.ExitCode)
			}
			time.Sleep(time.Millisecond * 15)
		}
	}
	p := start(rpc.Request{Args: []string{"/probe", "tty-fixture"}, PTY: true, Rows: 22, Cols: 61})
	wait(p.ID, "ready 22 61 foreground=true", false)
	call(rpc.Request{Op: rpc.OpProcessResize, ProcessID: p.ID, Rows: 34, Cols: 79})
	call(rpc.Request{Op: rpc.OpProcessInput, ProcessID: p.ID, Data: []byte("reconnect\n")})
	if end := wait(p.ID, "got reconnect 34 79", true); *end.ExitCode != 7 {
		t.Fatal(end)
	}
	for range 5 {
		early := start(rpc.Request{Args: []string{"/probe", "server-fixture"}})
		call(rpc.Request{Op: rpc.OpProcessSignal, ProcessID: early.ID, Signal: "TERM"})
		if end := wait(early.ID, "", true); *end.ExitCode != 143 {
			t.Fatalf("immediate signal returned %d", *end.ExitCode)
		}
	}
	p = start(rpc.Request{Args: []string{"/probe", "server-fixture"}})
	wait(p.ID, "listening", false)
	conn, err := m.DialProcessPort(ctx, key, 18080)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(conn)
	conn.Close()
	if err != nil || string(data) != "inside\n" {
		t.Fatalf("%q %v", data, err)
	}
	child, _ := id.New()
	b := Backend{Manager: m}
	if err = b.Fork(ctx, key, []string{child}); !errors.Is(err, rpc.ErrActiveProcesses) {
		t.Fatalf("active fork: %v", err)
	}
	call(rpc.Request{Op: rpc.OpProcessSignal, ProcessID: p.ID, Signal: "TERM"})
	if end := wait(p.ID, "listening", true); *end.ExitCode != 143 {
		t.Fatal(end)
	}
	if err = b.Fork(ctx, key, []string{child}); err != nil {
		t.Fatal(err)
	}
	if err = m.Lifecycle(ctx, "start", child, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Call(ctx, child, rpc.Request{Op: rpc.OpWrite, Path: "from-host", Data: []byte("merged")}); err != nil {
		t.Fatal(err)
	}
	if report, err := b.Merge(ctx, child); err != nil || report.Status != "merged" {
		t.Fatalf("merge %v %v", report, err)
	}
	res := call(rpc.Request{Op: rpc.OpExec, Args: []string{"/probe", "workspace-fixture"}})
	if res.ExitCode != 0 || res.Stdout != "merged" {
		t.Fatalf("stale synchronous workspace: %+v", res)
	}
	call(rpc.Request{Op: rpc.OpWrite, Path: "from-host", Data: []byte("after-merge")})
	p = start(rpc.Request{Args: []string{"/probe", "workspace-fixture"}})
	if end := wait(p.ID, "after-merge", true); *end.ExitCode != 0 {
		t.Fatal(end)
	}
	if string(call(rpc.Request{Op: rpc.OpRead, Path: "from-process"}).Data) != "after-merge" {
		t.Fatal("new process wrote to stale workspace")
	}
	p = start(rpc.Request{Args: []string{"/probe", "server-fixture"}})
	wait(p.ID, "listening", false)
	if _, err = b.Merge(ctx, child); !errors.Is(err, rpc.ErrActiveProcesses) {
		t.Fatalf("active merge: %v", err)
	}
	if err = m.WithForkView(ctx, key, func(workspace.View, string) { t.Fatal("exposed active workspace") }); !errors.Is(err, rpc.ErrActiveProcesses) {
		t.Fatalf("active distributed merge: %v", err)
	}
	if err = m.StopForRemoval(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Call(ctx, key, rpc.Request{Op: rpc.OpProcessRead, ProcessID: p.ID}); err == nil {
		t.Fatal("old process stayed reachable")
	}
	if err = m.Lifecycle(ctx, "rm", key, ""); err != nil {
		t.Fatal(err)
	}
	w.Spec.CacheProject = "process-e2e"
	w.Spec.CacheMounts = []cachemount.Mount{{Tool: "gomod", Mode: "locked", Lockfile: "go.sum"}}
	if err = m.CreateAssigned(ctx, key, "local", "none", nil, w); err != nil {
		t.Fatal(err)
	}
	if err = m.Lifecycle(ctx, "start", key, ""); err != nil {
		t.Fatal(err)
	}
	call(rpc.Request{Op: rpc.OpWrite, Path: "go.sum", Data: []byte("pinned")})
	p = start(rpc.Request{Args: []string{"/probe", "cache-fixture"}})
	if end := wait(p.ID, "", true); *end.ExitCode != 0 {
		t.Fatalf("cache exit: %+v", end)
	}
	res = call(rpc.Request{Op: rpc.OpExec, Args: []string{"/probe", "cache-fixture"}})
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "restored") {
		t.Fatalf("cache replay: %+v", res)
	}

	p = start(rpc.Request{Args: []string{"/probe", "server-fixture"}})
	wait(p.ID, "listening", false)
	waiting := make(chan error, 1)
	go func() {
		_, e := m.Call(ctx, key, rpc.Request{Op: rpc.OpProcessStart, Args: []string{"/probe", "cache-fixture"}})
		waiting <- e
	}()
	life, err := os.OpenFile(filepath.Join(m.path(key), "lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	for {
		err = unix.Flock(int(life.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(err, unix.EWOULDBLOCK) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		_ = unix.Flock(int(life.Fd()), unix.LOCK_UN)
		select {
		case e := <-waiting:
			t.Fatalf("contended cache returned early: %v", e)
		case <-time.After(time.Millisecond):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	life.Close()
	if err = m.StopForRemoval(ctx, key); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-waiting:
		if e == nil {
			t.Fatal("stop admitted a waiting cache start")
		}
	case <-ctx.Done():
		t.Fatal("stop did not cancel waiting cache checkout")
	}
	if err = m.Lifecycle(ctx, "rm", key, ""); err != nil {
		t.Fatal(err)
	}
	ref := workspace.Ref{Tenant: "test", Owner: "owner", Name: "project"}
	w.Spec.CacheMounts = nil
	w.Spec.Workspace = &ref
	if err = m.CreateAssigned(ctx, key, "local", "none", &ref, w); err != nil {
		t.Fatal(err)
	}
	if err = m.Lifecycle(ctx, "start", key, ""); err != nil {
		t.Fatal(err)
	}
	call(rpc.Request{Op: rpc.OpProcessCapabilities})
	call(rpc.Request{Op: rpc.OpWrite, Path: "from-host", Data: []byte("project")})
	saved := call(rpc.Request{Op: rpc.WorkspaceSave})
	if saved.Workspace == nil || saved.Workspace.Revision == "" {
		t.Fatal(saved)
	}
	res = call(rpc.Request{Op: rpc.OpExec, Args: []string{"/probe", "workspace-fixture"}})
	if res.Stdout != "project" {
		t.Fatalf("stale project workspace after save: %+v", res)
	}
	p = start(rpc.Request{Args: []string{"/probe", "server-fixture"}})
	wait(p.ID, "listening", false)
	if _, err = m.Call(ctx, key, rpc.Request{Op: rpc.WorkspaceSync}); !errors.Is(err, rpc.ErrActiveProcesses) {
		t.Fatalf("active project sync: %v", err)
	}
	call(rpc.Request{Op: rpc.OpProcessSignal, ProcessID: p.ID, Signal: "TERM"})
	wait(p.ID, "listening", true)
	source := t.TempDir()
	if err = os.WriteFile(filepath.Join(source, "from-host"), []byte("remote-merge"), 0600); err != nil {
		t.Fatal(err)
	}
	archive, err := os.CreateTemp(t.TempDir(), "workspace")
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	if _, err = workspace.Directory(source).Export(ctx, archive); err != nil {
		t.Fatal(err)
	}
	if _, err = archive.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	var installed error
	if err = m.WithForkView(ctx, key, func(v workspace.View, _ string) { installed = v.Install(ctx, archive, saved.Workspace.Revision) }); err != nil || installed != nil {
		t.Fatal(err, installed)
	}
	res = call(rpc.Request{Op: rpc.OpExec, Args: []string{"/probe", "workspace-fixture"}})
	if res.Stdout != "remote-merge" {
		t.Fatalf("stale cross-node workspace: %+v", res)
	}
	call(rpc.Request{Op: rpc.WorkspaceSync})

}
