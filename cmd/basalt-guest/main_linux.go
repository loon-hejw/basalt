// basalt-guest is installed only inside the trusted template.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/cgroups"
	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/procman"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/tracecontext"
	"github.com/mdlayher/vsock"
	"golang.org/x/sys/unix"
)

const userID = 1000

var toolEnv = []string{
	"PATH=/workspace/.venv/bin:/usr/local/bin:/usr/bin:/bin", "VIRTUAL_ENV=/workspace/.venv",
	"HOME=/home/sandbox", "USER=sandbox", "LOGNAME=sandbox", "LANG=C.UTF-8", "TMPDIR=/tmp",
}

type installContext struct{}

type guestGate struct {
	sync.RWMutex
	closing, quiesced bool
	retiredSeq        uint64
}

type guestAgent struct {
	guestGate
	cg                                 string
	image                              *rpc.GuestImage
	proxy                              string
	pid1Service, writable, install     bool
	hasCache                           bool
	processes                          atomic.Pointer[procman.Manager]
	writableExec                       sync.Mutex
}

func userHelperCmd(ctx context.Context, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, "/proc/self/exe", args...)
	c.Dir = rpc.Workspace
	c.Env = toolEnv
	c.Stderr = os.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: userID, Gid: userID}}
	return c
}

func waitCgroupEvent(ctx context.Context, dir, want string, interval time.Duration) error {
	for {
		data, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
		if err != nil {
			return err
		}
		if strings.Contains(string(data), want) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func syncFS(paths ...string) error {
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		if err = errors.Join(unix.Syncfs(int(f.Fd())), f.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (a *guestAgent) guestCommand(ctx context.Context, req rpc.StageCommand) (*exec.Cmd, error) {
	p := activePolicy.Load()
	if err := p.CheckEnv(req.Env); err != nil {
		return nil, err
	}
	if a.image != nil {
		if err := p.CheckEnv(a.image.Env); err != nil {
			return nil, err
		}
	}
	if p != nil {
		req.Timeout = p.Timeout(req.Timeout)
		req.Env = p.TrustEnv(req.Env, policy.GuestCA)
	}
	caches := rpc.GuestCaches(ctx)
	mode, env := "workspace-exec", append([]string{}, toolEnv...)
	if a.image != nil {
		mode = "image-exec"
		env = process.AppendImageEnv([]string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/home/sandbox", "TMPDIR=/tmp"}, a.image.Env)
	}
	req.Env = netutil.ProxyEnv(append(env, req.Env...), a.proxy)
	for _, c := range caches {
		m := cachemount.Mount{Tool: c.Tool}
		req.Env = append(req.Env, m.Variable()+"="+m.Target())
	}
	if a.image != nil {
		req.WorkingDir = cmp.Or(req.WorkingDir, a.image.WorkingDir, "/")
	} else {
		req.WorkingDir = cmp.Or(req.WorkingDir, rpc.Workspace)
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "/proc/self/exe", mode, string(raw))
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	if a.image != nil && a.image.Writable {
		cmd.Env = append(cmd.Env, "BASALT_IMAGE_WRITABLE=1")
	}
	if cacheDisk, installing := ctx.Value(installContext{}).(bool); installing {
		cmd.Env = append(cmd.Env, "BASALT_PACKAGE_INSTALL=1")
		if cacheDisk {
			cmd.Env = append(cmd.Env, "BASALT_INSTALL_CACHE_DISK=1")
		}
	}
	if len(caches) > 0 {
		data, _ := json.Marshal(caches)
		cmd.Env = append(cmd.Env, "BASALT_HELPER_CACHES="+string(data))
	}
	if p != nil {
		cfg, err := json.Marshal(p)
		if err != nil {
			return nil, err
		}
		cmd.Env = append(cmd.Env, "BASALT_HELPER_POLICY="+string(cfg))
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWIPC}
	return cmd, nil
}

type guestGroup struct {
	dir      string
	fd, kill *os.File
}

func newGuestGroup(group string) (*guestGroup, error) {
	dir, err := os.MkdirTemp(filepath.Join(group, "policy-workloads"), "exec-")
	if err != nil {
		return nil, err
	}
	fd, err := os.Open(dir)
	if err != nil {
		os.Remove(dir)
		return nil, err
	}
	kill, err := os.OpenFile(filepath.Join(dir, "cgroup.kill"), os.O_WRONLY, 0)
	if err != nil {
		fd.Close()
		os.Remove(dir)
		return nil, err
	}
	return &guestGroup{dir, fd, kill}, nil
}

func (g *guestGroup) close() error {
	defer os.Remove(g.dir)
	defer g.fd.Close()
	defer g.kill.Close()
	if _, err := g.kill.WriteString("1"); err != nil {
		return fmt.Errorf("reap task processes: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitCgroupEvent(ctx, g.dir, "populated 0\n", 10*time.Millisecond); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return errors.New("guest cgroup did not drain")
		}
		return err
	}
	return nil
}

func (a *guestAgent) runTool(ctx context.Context, req rpc.StageCommand, stdout, stderr io.Writer) (rpc.Result, error) {
	p := activePolicy.Load()
	ctx, cancel := process.WithTimeout(ctx, p.Timeout(req.Timeout))
	defer cancel()
	cmd, err := a.guestCommand(ctx, req)
	if err != nil {
		return rpc.Result{}, err
	}
	cg, err := newGuestGroup(a.cg)
	if err != nil {
		return rpc.Result{}, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = req.Stdin, stdout, stderr
	cmd.SysProcAttr.UseCgroupFD, cmd.SysProcAttr.CgroupFD = true, int(cg.fd.Fd())
	cmd.Cancel = func() error { _, err := cg.kill.WriteString("1"); return err }
	result, err := process.RunLimited(ctx, cmd, p.OutputLimit())
	return rpc.ProcessResult(result), errors.Join(err, cg.close())
}

func (a *guestAgent) guestProcess(ctx context.Context, r rpc.Request) (rpc.Result, error) {
	mgr := a.processes.Load()
	return rpc.ManagedProcess(mgr, r, func() (rpc.ProcessInfo, error) {
		p := activePolicy.Load()
		opts := rpc.StageCommand{Args: r.Args, Env: r.Env, WorkingDir: r.WorkingDir, Timeout: r.Timeout}
		cmd, err := a.guestCommand(context.WithoutCancel(ctx), opts)
		if err != nil {
			return rpc.ProcessInfo{}, err
		}
		cg, err := newGuestGroup(a.cg)
		if err != nil {
			return rpc.ProcessInfo{}, err
		}
		cmd.SysProcAttr.UseCgroupFD, cmd.SysProcAttr.CgroupFD = true, int(cg.fd.Fd())
		cmd.Env = append(cmd.Env, "BASALT_PROCESS_INIT=1")
		return mgr.Start(cmd, r.PTY, r.Rows, r.Cols, p.OutputLimit(), p.Timeout(r.Timeout), func(int) error { return cg.close() })
	})
}

func workspaceFile(op, path string) error {
	if os.Geteuid() != userID {
		return errors.New("workspace helper requires sandbox identity")
	}
	root, err := os.OpenRoot(rpc.Workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	switch op {
	case rpc.OpTree:
		var req rpc.Request
		if err := json.NewDecoder(io.LimitReader(os.Stdin, rpc.MaxMessage)).Decode(&req); err != nil {
			return err
		}
		tree, err := rpc.DirectoryTree(root, req, (&policy.Policy{DenyRead: req.TreeDeny}).PermitsRead)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(tree.Data)
		return err
	case rpc.OpWrite:
		data, err := safefs.ReadLimited(os.Stdin, rpc.MaxFile)
		if err != nil {
			return err
		}
		return safefs.WriteFile(root, path, data)
	}
	var check func(string) bool
	if raw := os.Getenv("BASALT_FILE_POLICY"); raw != "" {
		var p policy.Policy
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return err
		}
		check = p.PermitsRead
	}
	if op == rpc.OpCacheDigest {
		digest, err := cachemount.FileDigest(context.Background(), rpc.Workspace, check)(path)
		if err != nil {
			return err
		}
		_, err = io.WriteString(os.Stdout, digest)
		return err
	}
	data, err := safefs.ReadFileChecked(root, path, check)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(data)
	return err
}

type hostOnly struct{ net.Listener }

func (l hostOnly) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if a, ok := c.RemoteAddr().(*vsock.Addr); ok && a.ContextID == vsock.Host {
			return c, nil
		}
		c.Close()
	}
}

func parseCmdline() (map[string]string, error) {
	raw, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		return nil, err
	}
	kv := map[string]string{}
	for _, f := range strings.Fields(string(raw)) {
		k, v, _ := strings.Cut(f, "=")
		kv[k] = v
	}
	return kv, nil
}

func (a *guestAgent) handleRPC(ctx context.Context, req rpc.Request) (rpc.Result, error) {
	switch req.Op {
	case rpc.OpInstall, rpc.OpShutdown, rpc.OpProcessReset, rpc.OpWorkspacePrepare, rpc.OpQuiesce, rpc.OpPostRestore:
		a.Lock()
		defer a.Unlock()
	default:
		a.RLock()
		defer a.RUnlock()
	}
	if req.Op == rpc.OpPostRestore {
		return rpc.Result{}, a.postRestore(req.Data)
	}
	if a.closing {
		return rpc.Result{}, errors.New("VM stopping")
	}
	switch req.Op {
	case rpc.OpProcessReset:
		a.processes.Swap(&procman.Manager{}).Close()
		return rpc.Result{}, nil
	case rpc.OpShutdown:
		a.closing = true
		a.processes.Load().Close()
		if a.pid1Service {
			return rpc.Result{TakeReply: handoffShutdown}, nil
		}
		if err := syncFS("/"); err != nil {
			return rpc.Result{}, err
		}
		return rpc.Result{AfterSend: func() {
			if err := requestGuestShutdown(); err != nil {
				fmt.Fprintln(os.Stderr, "request guest shutdown:", err)
			}
		}}, nil
	case rpc.OpInstall:
		if !a.install || a.image == nil {
			return rpc.Result{}, errors.New("package installation is disabled")
		}
		if err := rpc.ValidatePackages(req.Args); err != nil {
			return rpc.Result{}, err
		}
		return a.runTool(context.WithValue(ctx, installContext{}, a.hasCache), rpc.StageCommand{Args: req.Args, WorkingDir: "/"}, nil, nil)
	case rpc.OpSnapshotSupport:
		if !a.pid1Service {
			return rpc.Result{}, rpc.ErrUnknownTool
		}
		return rpc.Result{Stdout: rpc.OpSnapshotSupport}, nil
	case rpc.OpQuiesce:
		if !a.pid1Service {
			return rpc.Result{}, rpc.ErrUnknownTool
		}
		return rpc.Result{}, a.quiesce(ctx)
	case rpc.OpPolicy:
		return rpc.Result{}, configurePolicy(req.Data, a.cg)
	case rpc.OpWorkspacePrepare:
		if a.processes.Load().Active() {
			return rpc.Result{}, rpc.ErrActiveProcesses
		}
		return prepareProject()
	case rpc.OpHealth:
		var caps []byte
		if a.pid1Service {
			caps = []byte(rpc.Sealed)
		}
		ready := "ready"
		if a.image != nil {
			ready = "ready:oci"
			if a.writable {
				ready += ":rw"
			}
			if a.install {
				ready += ":install"
			}
		}
		return rpc.Result{Stdout: ready, Data: caps}, nil
	}
	if a.writable && req.Op == rpc.OpExec {
		a.writableExec.Lock()
		defer a.writableExec.Unlock()
	}
	if rpc.IsProcessOp(req.Op) {
		return a.guestProcess(ctx, req)
	}
	validation := req
	if validation.Op == rpc.OpCacheDigest {
		validation.Op = rpc.OpRead
	}
	if err := validation.ValidateTool(); err != nil {
		return rpc.Result{}, err
	}
	if req.Op == rpc.OpExec {
		return a.runTool(ctx, rpc.StageCommand{Args: req.Args, Timeout: req.Timeout, Env: req.Env, WorkingDir: req.WorkingDir}, req.Stdout, req.Stderr)
	}
	c := userHelperCmd(ctx, "file", req.Op, req.Path)
	c.Stderr = nil
	if p := activePolicy.Load(); p != nil && len(p.DenyRead) > 0 {
		b, err := json.Marshal(p)
		if err != nil {
			return rpc.Result{}, err
		}
		c.Env = append(append([]string{}, c.Env...), "BASALT_FILE_POLICY="+string(b))
	}
	c.Stdin = bytes.NewReader(req.Data)
	if req.Op == rpc.OpTree {
		raw, err := json.Marshal(req)
		if err != nil {
			return rpc.Result{}, err
		}
		c.Stdin = bytes.NewReader(raw)
	}
	data, err := c.Output()
	if e, ok := err.(*exec.ExitError); ok {
		return rpc.Result{}, fmt.Errorf("workspace: %s", strings.TrimSpace(string(e.Stderr)))
	}
	return rpc.Result{Data: data}, err
}

func serve() error {
	a := &guestAgent{pid1Service: os.Getenv("BASALT_PID1_SERVICE") == "1"}
	if a.pid1Service {
		unix.CloseOnExec(3)
	}
	groups, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(groups), "\n") {
		if v, ok := strings.CutPrefix(line, "0::"); ok {
			a.cg = filepath.Join("/sys/fs/cgroup", v)
			break
		}
	}
	if a.cg == "" {
		return errors.New("cgroup v2 delegation is required")
	}
	if a.cg != "/sys/fs/cgroup" {
		agentDir := filepath.Join(a.cg, "agent")
		if err := os.MkdirAll(agentDir, 0755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(agentDir, "cgroup.procs"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			return err
		}
	}
	if err := setGuestPids(a.cg, cgroups.DefaultPidsMax); err != nil {
		return err
	}
	l, err := vsock.Listen(rpc.AgentPort, nil)
	if err != nil {
		return err
	}
	defer l.Close()
	kv, err := parseCmdline()
	if err != nil {
		return err
	}
	if kv["basalt.egress"] == "1" {
		proxy, err := net.Listen("tcp4", "127.0.0.1:3128")
		if err != nil {
			return err
		}
		defer proxy.Close()
		a.proxy = "http://" + proxy.Addr().String()
		go netutil.Forward(proxy, func() (net.Conn, error) { return vsock.Dial(vsock.Host, rpc.ProxyPort, nil) })
	}
	a.writable = kv["basalt.writable-root"] == "1"
	a.install = a.writable && kv["basalt.package-install"] == "1"
	cacheDevice := kv["basalt.cache"]
	a.hasCache = cacheDevice != ""
	if a.hasCache {
		if err := mountCacheDisk(cacheDevice, kv["basalt.cache-bytes"], kv["basalt.cache-inodes"]); err != nil {
			return err
		}
	}
	if cacheDevice != "vdb" {
		if a.image, err = mountImage(a.writable); err != nil {
			return err
		}
		if a.image != nil {
			a.image.Writable = a.writable
		}
	}
	a.processes.Store(&procman.Manager{})
	defer func() { a.processes.Load().Close() }()
	server := rpc.NewServer(a.handleRPC, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.Lock()
		defer a.Unlock()
		if a.closing {
			http.Error(w, "VM stopping", 503)
			return
		}
		if a.processes.Load().Active() {
			http.Error(w, rpc.ErrActiveProcesses.Error(), http.StatusConflict)
			return
		}
		projectFiles(w, r)
	}), a.stageServer())
	server.Handler = rpc.WithGuestCacheRoutes(server.Handler, http.HandlerFunc(a.cacheTransfer))
	server.Handler = tracecontext.Handler("basalt.guest.preview", a.guestPreview(server.Handler))
	return server.Serve(hostOnly{l})
}

func main() {
	var err error
	arg := ""
	if len(os.Args) >= 2 {
		arg = os.Args[1]
	}
	switch {
	case len(os.Args) == 3 && arg == "dependency-cache":
		err = cacheHelper(os.Args[2])
	case len(os.Args) == 4 && arg == "file":
		err = workspaceFile(os.Args[2], os.Args[3])
	case len(os.Args) == 3 && (arg == "image-exec" || arg == "workspace-exec"):
		err = runImageCommand(os.Args[2], arg == "image-exec")
	case arg == "stage-import" || arg == "stage-export":
		err = stageFile(os.Args[1:])
	case arg == "project-export" || arg == "project-stage":
		err = projectHelper(os.Args[1:])
	case os.Getpid() == 1:
		err = guestInit()
	default:
		err = serve()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, filetree.ErrArchiveLimit) {
			os.Exit(65)
		}
		os.Exit(1)
	}
}
