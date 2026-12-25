package isolation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/procman"
	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/sys/unix"
)

const (
	ProcessCommand   = "__sandbox_process"
	QuiesceProcesses = "quiesce_session_processes"
	workspaceSource  = "/run/.basalt-workspace-source"
)

func openProcessHelper() (*os.File, error) {
	f, err := os.Open("/proc/self/exe")
	if err != nil {
		return nil, err
	}
	if err := process.CheckStaticELF(f); err != nil {
		f.Close()
		return nil, errors.New("session processes require the static Linux release")
	}
	return f, nil
}

func serveProcesses(c Config, exe *os.File) error {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return err
	}
	files := os.NewFile(4, "process listener")
	listener, err := net.FileListener(files)
	files.Close()
	if err != nil {
		return err
	}
	defer listener.Close()
	channel := os.NewFile(5, "cache requests")
	unix.CloseOnExec(5)
	defer channel.Close()
	if c.ProxySocket != "" {
		l, err := net.Listen("tcp4", "127.0.0.1:3128")
		if err != nil {
			return err
		}
		defer l.Close()
		go netutil.Forward(l, func() (net.Conn, error) { return net.Dial("unix", netutil.NativeProxySocket) })
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	admission, quiesce := context.WithCancel(ctx)
	defer quiesce()
	var manager procman.Manager
	defer manager.Close()
	server := rpc.NewServer(func(req context.Context, r rpc.Request) (rpc.Result, error) {
		switch r.Op {
		case QuiesceProcesses:
			quiesce()
			manager.Close()
			return rpc.Result{}, nil
		case rpc.OpStop:
			quiesce()
			manager.Close()
			return rpc.Result{AfterSend: stop}, nil
		}
		if r.Op != rpc.OpExec && r.Op != rpc.OpProcessStart {
			return rpc.ManagedProcess(&manager, r, nil)
		}
		if r.Op == rpc.OpProcessStart {
			if err := admission.Err(); err != nil {
				return rpc.Result{}, err
			}
			setup, cancel := context.WithCancel(req)
			detach := context.AfterFunc(admission, cancel)
			defer cancel()
			defer detach()
			req = setup
		}
		if err := r.ValidateTool(); err != nil {
			return rpc.Result{}, err
		}
		cfg := c
		cfg.ProcessHandle = r.Op == rpc.OpProcessStart
		cfg.Args, cfg.Env = r.Args, append(slices.Clone(c.Env), r.Env...)
		cfg.WorkingDir = cmp.Or(r.WorkingDir, cfg.WorkingDir)
		p := c.ProcessPolicy
		if err := p.CheckEnv(r.Env); err != nil {
			return rpc.Result{}, err
		}
		if c.ProxySocket != "" {
			cfg.Env = netutil.ProxyEnv(cfg.Env, "http://127.0.0.1:3128")
			if c.CAFile != "" {
				cfg.Env = p.TrustEnv(cfg.Env, policy.GuestCA)
			}
		}
		var caches []*os.File
		var release func(int) error
		if len(c.ProcessCaches) != 0 {
			var err error
			if caches, release, err = requestCacheFiles(req, channel); err != nil {
				return rpc.Result{}, err
			}
			defer func() {
				for _, f := range caches {
					f.Close()
				}
			}()
			if len(caches) != len(c.ProcessCaches) {
				_ = release(1)
				return rpc.Result{}, errors.New("cache handle count mismatch")
			}
			for _, mount := range c.ProcessCaches {
				cfg.CacheMounts = append(cfg.CacheMounts, cachemount.Lease{Mount: mount})
				cfg.Env = append(cfg.Env, mount.Variable()+"="+mount.Target())
			}
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			if release != nil {
				_ = release(1)
			}
			return rpc.Result{}, err
		}
		lifetime := context.Background()
		if r.Op == rpc.OpExec {
			var cancel context.CancelFunc
			lifetime, cancel = process.WithTimeout(req, p.Timeout(r.Timeout))
			defer cancel()
		}
		cmd := exec.CommandContext(lifetime, "/proc/self/fd/3", ProcessCommand)
		cmd.Env = []string{"BASALT_SANDBOX_INIT=" + string(raw)}
		cmd.ExtraFiles = append([]*os.File{exe}, caches...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWPID | unix.CLONE_NEWNS | unix.CLONE_NEWIPC, AmbientCaps: []uintptr{unix.CAP_SYS_ADMIN, unix.CAP_SETPCAP, unix.CAP_DAC_OVERRIDE}}
		if r.Op == rpc.OpExec {
			cmd.Stdout, cmd.Stderr = r.Stdout, r.Stderr
			out, err := process.RunLimited(lifetime, cmd, p.OutputLimit())
			if release != nil {
				code := out.ExitCode
				if err != nil || out.TimedOut {
					code = 1
				}
				err = errors.Join(err, release(code))
			}
			return rpc.ProcessResult(out), err
		}
		return rpc.ManagedProcess(&manager, r, func() (rpc.ProcessInfo, error) {
			return manager.Start(cmd, r.PTY, r.Rows, r.Cols, p.OutputLimit(), p.Timeout(r.Timeout), release)
		})
	}, nil)
	rpcHandler := server.Handler
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			forwardProcessPort(w, r)
			return
		}
		rpcHandler.ServeHTTP(w, r)
	})
	go func() { <-ctx.Done(); _ = server.Close() }()
	if err = server.Serve(listener); errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func ProcessInit() error {
	c, err := initPreamble("invalid process namespace")
	if err != nil {
		return err
	}
	if !c.Resident || !filepath.IsLocal(c.WorkspaceRelative) {
		return errors.New("invalid process configuration")
	}
	_ = unix.Close(3)
	if err = unix.Mount("", "/", "", unix.MS_PRIVATE|unix.MS_REC, ""); err != nil {
		return err
	}
	if err = unix.Mount("proc", "/proc", "proc", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
		return err
	}
	work, err := safefs.OpenPhysicalDirectory(filepath.Join(workspaceSource, c.WorkspaceRelative))
	if err != nil {
		return err
	}
	from := fmt.Sprintf("/proc/self/fd/%d", work.Fd())
	err = bind("/", from, rpc.Workspace, false)
	if err == nil && c.WorkspaceTarget != "" && c.WorkspaceTarget != rpc.Workspace {
		err = bind("/", from, c.WorkspaceTarget, false)
	}
	work.Close()
	if err != nil {
		return err
	}
	if err = unix.Unmount(workspaceSource, unix.MNT_DETACH); err != nil {
		return err
	}
	for i, m := range c.CacheMounts {
		fd := 4 + i
		if target, e := safefs.OpenPhysicalDirectory(m.Target()); e == nil {
			err = unix.MoveMount(fd, "", int(target.Fd()), "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH)
			target.Close()
		} else {
			err = e
		}
		_ = unix.Close(fd)
		if err != nil {
			return err
		}
	}
	if err = c.maskWorkload(); err != nil {
		return err
	}
	return enterWorkload(c)
}

func forwardProcessPort(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/port/"))
	if err != nil || r.URL.Path != "/port/"+strconv.Itoa(n) || n < 1 || n > 65535 || n == 3128 {
		http.Error(w, "invalid port", 400)
		return
	}
	dest, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(r.Context(), "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(n)))
	if err != nil {
		http.Error(w, "connection failed", 502)
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		dest.Close()
		return
	}
	if _, err = fmt.Fprint(rw, "HTTP/1.1 200 Connection Established\r\n\r\n"); err == nil {
		err = rw.Flush()
	}
	if err != nil {
		conn.Close()
		dest.Close()
		return
	}
	_ = conn.SetDeadline(time.Time{})
	netutil.Relay(&netutil.BufferedConn{Conn: conn, Reader: rw.Reader}, dest)
}
