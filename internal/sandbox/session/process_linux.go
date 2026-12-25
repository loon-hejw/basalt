package session

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container/isolation"
	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/sys/unix"
)

const ProcessCommand = "__session_processes"

func processAllowed(t Task) bool {
	return t.Workload == nil || (t.Workload.Spec.Mode == driver.ModeSession && t.Workload.Isolation != "landlock")
}

func (m *Manager) withProcessSocket(id string, fn func(path string) error) error {
	dir, err := safefs.OpenPhysicalDirectory(m.path(id))
	if err != nil {
		return err
	}
	defer dir.Close()
	return fn(fmt.Sprintf("/proc/self/fd/%d/process.sock", dir.Fd()))
}

func (m *Manager) processes(ctx context.Context, t Task, r rpc.Request) (out rpc.Result, err error) {
	if !processAllowed(t) {
		return out, rpc.ErrUnknownTool
	}
	err = m.withProcessSocket(t.ID, func(path string) error {
		if r.Op == rpc.OpProcessCapabilities || r.Op == rpc.OpProcessStart {
			if err := m.startProcesses(ctx, t.ID, path); err != nil {
				return err
			}
		}
		var e error
		out, e = rpc.Local(path).Call(ctx, r)
		if errors.Is(e, os.ErrNotExist) || errors.Is(e, unix.ECONNREFUSED) {
			if r.Op == rpc.OpProcessList {
				out = rpc.Result{Data: []byte("[]")}
				return nil
			}
			return rpc.ErrProcessNotFound
		}
		return e
	})
	return out, err
}

func (m *Manager) startProcesses(ctx context.Context, id, path string) error {
	startup, err := m.lockFile(ctx, id, "process-start.lock", unix.LOCK_EX, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return err
	}
	defer startup.Close()
	alive, err := os.OpenFile(filepath.Join(m.path(id), "process-life.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer alive.Close()
	if err = unix.Flock(int(alive.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
		return nil
	} else if err != nil {
		return err
	}
	overlay, err := m.lockFile(ctx, id, "overlay.lock", unix.LOCK_EX, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return err
	}
	defer overlay.Close()
	if err = os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	l.SetUnlinkOnClose(false)
	fail := true
	defer func() {
		if fail {
			_ = os.Remove(path)
		}
	}()
	if err = os.Chmod(path, 0600); err != nil {
		l.Close()
		return err
	}
	lf, err := l.File()
	l.Close()
	if err != nil {
		return err
	}
	defer lf.Close()
	bundle := ""
	if m.runtimeDir != "" {
		bundle = filepath.Dir(m.runtimeDir)
	}
	logPath := filepath.Join(m.path(id), "process-supervisor.log")
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	cmd := exec.Command("/proc/self/exe", ProcessCommand, bundle, m.tasksDir, id)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{lf, alive}
	cmd.Stderr = log
	err = cmd.Start()
	log.Close()
	if err != nil {
		return err
	}
	lf.Close()
	alive.Close()
	done, ready := make(chan error, 1), make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	startupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	go func() {
		r, e := rpc.Local(path).Call(startupCtx, rpc.Request{Op: rpc.OpProcessCapabilities})
		if e == nil && r.Stdout != rpc.ProcessCapability {
			e = rpc.ErrUnknownTool
		}
		ready <- e
	}()
	select {
	case err = <-ready:
		if err == nil {
			fail = false
			return nil
		}
	case err = <-done:
		if err == nil {
			err = errors.New("supervisor exited")
		}
	case <-startupCtx.Done():
		err = startupCtx.Err()
	}
	_ = cmd.Process.Kill()
	logText, _ := os.ReadFile(logPath)
	return fmt.Errorf("start session processes: %w %s", err, logText)
}

// RunProcessSupervisor owns the mount, network namespace and cache reservations until cleanup.
func RunProcessSupervisor(bundle, tasks, id string) error {
	m, err := OpenAt(bundle, tasks)
	if err != nil {
		return err
	}
	t, err := m.Running(id)
	if err != nil {
		return err
	}
	if !processAllowed(t) {
		return rpc.ErrUnknownTool
	}
	lf, alive := os.NewFile(3, "process listener"), os.NewFile(4, "process lifetime")
	defer lf.Close()
	defer alive.Close()
	defer os.Remove(filepath.Join(m.path(id), "process.sock"))
	host, inner, err := isolation.ProcessSocketPair()
	if err != nil {
		return err
	}
	defer host.Close()
	defer inner.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = isolation.ServeProcessCaches(ctx, host, func(checkoutCtx context.Context) (*cachemount.Set, error) {
			if t.Workload == nil || len(t.Workload.Spec.CacheMounts) == 0 {
				return nil, errors.New("no cache mounts")
			}
			return m.acquireCache(checkoutCtx, m.resolveWorkspace(m.dataPath(id), t, execution{}), t.Workload)
		})
	}()
	res, err := m.runCommand(ctx, m.dataPath(id), t, execution{processFiles: []*os.File{lf, inner}, stderr: os.Stderr}, rpc.Request{})
	cancel()
	<-done
	if err == nil && res.ExitCode != 0 {
		return fmt.Errorf("namespace exited %d: %s", res.ExitCode, res.Stderr)
	}
	return err
}

func (m *Manager) quiesceProcesses(ctx context.Context, id string) error {
	return m.withProcessSocket(id, func(path string) error {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		_, err := rpc.Local(path).Call(ctx, rpc.Request{Op: isolation.QuiesceProcesses})
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ECONNREFUSED) {
			return nil
		}
		return err
	})
}

func (m *Manager) stopProcesses(ctx context.Context, id string) error {
	return m.withProcessSocket(id, func(path string) error {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		startup, err := m.lockFile(ctx, id, "process-start.lock", unix.LOCK_EX, os.O_CREATE|os.O_RDWR)
		if err != nil {
			return err
		}
		defer startup.Close()
		if _, err = rpc.Local(path).Call(ctx, rpc.Request{Op: rpc.OpStop}); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ECONNREFUSED) {
			return err
		}
		alive, err := m.lockFile(ctx, id, "process-life.lock", unix.LOCK_EX, os.O_CREATE|os.O_RDWR)
		if err != nil {
			return err
		}
		return alive.Close()
	})
}

func (m *Manager) checkIdleProcesses(ctx context.Context, t Task) error {
	if !processAllowed(t) {
		return nil
	}
	r, err := m.processes(ctx, t, rpc.Request{Op: rpc.OpProcessList})
	if err != nil {
		return err
	}
	return rpc.CheckIdleProcesses(r)
}

// DialProcessPort opens a TCP stream on this session's private loopback.
func (m *Manager) DialProcessPort(ctx context.Context, id string, port int) (net.Conn, error) {
	if port < 1 || port > 65535 || port == 3128 {
		return nil, errors.New("invalid preview port")
	}
	lease, err := m.lock(ctx, id, unix.LOCK_SH)
	if err != nil {
		return nil, err
	}
	defer lease.Close()
	t, err := m.Running(id)
	if err != nil {
		return nil, err
	}
	if !processAllowed(t) {
		return nil, rpc.ErrUnknownTool
	}
	var out net.Conn
	err = m.withProcessSocket(id, func(path string) error {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
		if err != nil {
			return err
		}
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
		if _, err = fmt.Fprintf(conn, "CONNECT /port/%d HTTP/1.1\r\nHost: localhost\r\n\r\n", port); err == nil {
			reader := bufio.NewReader(conn)
			resp, e := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
			if e == nil && resp.StatusCode == 200 {
				out = &netutil.BufferedConn{Conn: conn, Reader: reader}
				return nil
			}
			err = e
			if err == nil {
				err = errors.New("session preview returned " + strconv.Itoa(resp.StatusCode))
			}
		}
		conn.Close()
		return err
	})
	return out, err
}

func (m *Manager) residentExec(ctx context.Context, t Task, r rpc.Request) (out rpc.Result, used bool, err error) {
	if !processAllowed(t) {
		return out, false, nil
	}
	err = m.withProcessSocket(t.ID, func(path string) error {
		if _, e := os.Lstat(path); errors.Is(e, os.ErrNotExist) {
			return nil
		} else if e != nil {
			used = true
			return e
		}
		var e error
		out, e = rpc.Local(path).Call(ctx, r)
		if errors.Is(e, unix.ECONNREFUSED) {
			return nil
		}
		used = true
		return e
	})
	return out, used, err
}
