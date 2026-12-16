//go:build darwin

package microvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/egress"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/image/ext4"
	"github.com/hejw/basalt/internal/registry"
	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/sys/unix"
)

type VZConfig struct {
	Kernel         string   `json:"kernel"`
	Template       string   `json:"template"`
	Version        string   `json:"template_version"`
	Helper         string   `json:"helper"`
	DenyCIDRs      []string `json:"deny_cidrs,omitempty"`
	ProtectedHosts []string `json:"protected_hosts,omitempty"`
}
type VZBackend struct {
	config           VZConfig
	configPath, root string
	images           *image.Store
}
type vzTask struct {
	Instance  driver.Instance `json:"instance"`
	ImageDisk string          `json:"image_disk,omitempty"`
}

func OpenVZ(config, root, exe string) (*VZBackend, error) {
	if config == "" {
		config = os.Getenv("BASALT_VM_CONFIG")
	}
	if config == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return nil, err
		}
		config = filepath.Join(dir, "basalt", "vz.json")
	}
	var c VZConfig
	if err := storage.ReadJSON(config, &c); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(c.Kernel) || !filepath.IsAbs(c.Template) || c.Version == "" {
		return nil, errors.New("VZ requires absolute kernel and template paths and a template_version")
	}
	if c.Helper == "" {
		if exe == "" {
			var err error
			exe, err = os.Executable()
			if err != nil {
				return nil, err
			}
		}
		c.Helper = filepath.Join(filepath.Dir(exe), "basalt-vz-helper")
	}
	if !filepath.IsAbs(c.Helper) || !filepath.IsAbs(root) {
		return nil, errors.New("VZ helper and state root must be absolute")
	}
	config, err := filepath.Abs(config)
	if err != nil {
		return nil, err
	}
	return &VZBackend{c, config, root, image.NewStore(root)}, nil
}
func (b *VZBackend) Name() string          { return driver.MicroVM }
func (b *VZBackend) IsolationMode() string { return "vz" }
func (b *VZBackend) Capabilities() driver.Capabilities {
	return driver.Capabilities{Modes: []driver.Mode{driver.ModeSession, driver.ModeJob}, Networks: []driver.NetworkPolicy{driver.NetNone, driver.NetEgress}, SupportsOCIImages: true, KernelIsolation: true}
}
func findResize2fs() (string, error) {
	if p, err := exec.LookPath("resize2fs"); err == nil {
		return p, nil
	}
	for _, p := range []string{"/opt/homebrew/opt/e2fsprogs/sbin/resize2fs", "/usr/local/opt/e2fsprogs/sbin/resize2fs"} {
		if unix.Access(p, unix.X_OK) == nil {
			return p, nil
		}
	}
	return "", errors.New("resize2fs not found (install e2fsprogs or add it to PATH)")
}

func (b *VZBackend) Doctor(context.Context) error {
	if runtime.GOARCH != "arm64" {
		return errors.New("VZ requires Apple Silicon")
	}
	for _, path := range []string{b.config.Kernel, b.config.Template, b.config.Helper} {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("expected regular VZ file: %s", path)
		}
	}
	if err := unix.Access(b.config.Helper, unix.X_OK); err != nil {
		return err
	}
	_, err := findResize2fs()
	return err
}
func (b *VZBackend) dir(key string) string { return filepath.Join(b.root, "vz", key) }
func (b *VZBackend) load(key string) (vzTask, error) {
	var task vzTask
	if !id.Valid(key) {
		return task, errors.New("invalid sandbox ID")
	}
	err := storage.ReadJSON(filepath.Join(b.dir(key), "task.json"), &task)
	return task, err
}
func saveVZ(dir string, t vzTask) error {
	return storage.WriteJSON(filepath.Join(dir, "task.json"), t, 0700, 0600)
}
func (b *VZBackend) Create(ctx context.Context, s driver.Spec) (driver.Instance, error) {
	var v driver.Instance
	s = s.WithDefaults()
	s.Driver = driver.MicroVM
	if err := driver.ApplyPolicy(&s); err != nil {
		return v, err
	}
	if err := driver.Validate(b.Name(), b.Capabilities(), s); err != nil {
		return v, err
	}
	if err := s.ValidateRoot(b.Name()); err != nil {
		return v, err
	}
	if len(s.CacheMounts) > 0 || s.Workspace != nil || s.Storage != "" && s.Storage != "local" {
		return v, errors.New("VZ requires local storage and a local workspace")
	}
	if s.Template != "" && s.Template != b.config.Version {
		return v, errors.New("unknown VZ boot template")
	}
	if s.CPUs == 0 {
		s.CPUs = 2
	}
	if s.CPUs != float64(int(s.CPUs)) {
		return v, errors.New("VZ CPU allocation must be integral")
	}
	if s.MemoryMiB == 0 {
		s.MemoryMiB = 512
	}
	if err := b.Doctor(ctx); err != nil {
		return v, err
	}
	if s.ID == "" {
		var err error
		s.ID, err = id.New()
		if err != nil {
			return v, err
		}
	}
	if err := storage.PrivateStateRoot(b.root); err != nil {
		return v, err
	}
	base := filepath.Join(b.root, "vz")
	if err := storage.PrivateDirectory(base); err != nil {
		return v, err
	}
	dir, err := os.MkdirTemp(base, ".creating-")
	if err != nil {
		return v, err
	}
	defer os.RemoveAll(dir)
	disk := filepath.Join(dir, "root.ext4")
	if err := unix.Clonefile(b.config.Template, disk, unix.CLONE_NOFOLLOW); err != nil {
		return v, fmt.Errorf("APFS clone boot disk: %w", err)
	}
	if err := os.Chmod(disk, 0600); err != nil {
		return v, err
	}
	info, err := os.Stat(disk)
	if err != nil {
		return v, err
	}
	if s.DiskGiB == 0 {
		s.DiskGiB = int((info.Size() + (1 << 30) - 1) >> 30)
	}
	if size := int64(s.DiskGiB) << 30; size != info.Size() {
		if size < info.Size() {
			return v, errors.New("requested disk is smaller than the boot template")
		}
		if err := os.Truncate(disk, size); err != nil {
			return v, err
		}
		resizeBin, err := findResize2fs()
		if err != nil {
			return v, err
		}
		if msg, err := exec.CommandContext(ctx, resizeBin, "-f", disk).CombinedOutput(); err != nil {
			return v, fmt.Errorf("resize VZ root disk: %w: %s", err, msg)
		}
	}
	var imgDisk string
	if s.Image != "" {
		m, err := registry.Ensure(ctx, b.images, s.Image)
		if err != nil {
			return v, err
		}
		lock, err := b.images.LockLayers(true)
		if err != nil {
			return v, err
		}
		defer lock.Close()
		var mounts []string
		if s.Mode == driver.ModeJob && s.WorkingDir != "" {
			mounts = append(mounts, s.WorkingDir)
		}
		if s.Policy != nil && len(s.Policy.Secrets) > 0 {
			mounts = append(mounts, "/run/basalt-trust")
		}
		src, err := ext4.Materialize(ctx, b.images, m, b.config.Version, mounts...)
		if err != nil {
			return v, err
		}
		imgDisk = "image.ext4"
		if err := unix.Clonefile(src, filepath.Join(dir, imgDisk), unix.CLONE_NOFOLLOW); err != nil {
			return v, err
		}
		if s.Mode == driver.ModeJob && len(s.Args) == 0 {
			s.Args = append(slices.Clone(m.Entrypoint), m.Cmd...)
		}
	}
	v = driver.Instance{ID: s.ID, Driver: b.Name(), IsolationMode: "vz", State: taskstate.Stopped, Spec: s}
	if err := saveVZ(dir, vzTask{v, imgDisk}); err != nil {
		return driver.Instance{}, err
	}
	return v, os.Rename(dir, b.dir(s.ID))
}
func vzSockets(key string) (string, error) {
	base := filepath.Join("/tmp", "basalt-vz-"+strconv.Itoa(os.Geteuid()))
	if err := storage.PrivateDirectory(base); err != nil {
		return "", err
	}
	return filepath.Join(base, key), nil
}
func (b *VZBackend) Start(ctx context.Context, key string) error {
	t, err := b.load(key)
	if err != nil {
		return err
	}
	sockets, err := vzSockets(key)
	if err != nil {
		return err
	}
	if t.Instance.State == taskstate.Running {
		_, err := rpc.Local(filepath.Join(sockets, "guest.sock")).Call(ctx, rpc.Request{Op: rpc.OpHealth})
		return err
	}
	if t.Instance.State != taskstate.Stopped {
		return fmt.Errorf("cannot start VZ sandbox in state %s", t.Instance.State)
	}
	rd, wr, err := os.Pipe()
	if err != nil {
		return err
	}
	defer rd.Close()
	defer wr.Close()
	cmd := exec.Command(b.config.Helper, b.configPath, b.root, key, sockets)
	cmd.ExtraFiles = []*os.File{wr}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	log, err := os.OpenFile(filepath.Join(b.dir(key), "console.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		return err
	}
	wr.Close()
	go cmd.Wait()
	stopCancel := context.AfterFunc(ctx, func() {
		_ = rd.Close()
		_ = cmd.Process.Kill()
	})
	var msg string
	err = json.NewDecoder(rd).Decode(&msg)
	stopCancel()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("VZ startup failed (see console.log): %w", err)
	}
	if msg != "" {
		return errors.New(msg)
	}
	return nil
}
func (b *VZBackend) Stop(ctx context.Context, key string) error {
	t, err := b.load(key)
	if err != nil {
		return err
	}
	if t.Instance.State == taskstate.Stopped {
		return nil
	}
	dir, err := vzSockets(key)
	if err != nil {
		return err
	}
	_, err = rpc.Local(filepath.Join(dir, "control.sock")).Call(ctx, rpc.Request{Op: rpc.OpShutdown})
	return err
}
func (b *VZBackend) Remove(ctx context.Context, key string, force bool) error {
	if force {
		v, err := b.Inspect(ctx, key)
		if err != nil {
			return err
		}
		if v.State == taskstate.Running {
			if err := b.Stop(ctx, key); err != nil {
				return err
			}
		}
	}
	if _, err := b.load(key); err != nil {
		return err
	}
	f, err := vzWriter(b.dir(key))
	if err != nil {
		return err
	}
	defer f.Close()
	t, err := b.load(key)
	if err != nil {
		return err
	}
	if t.Instance.State != taskstate.Stopped && t.Instance.State != taskstate.Faulted {
		return errors.New("VZ writer has not stopped")
	}
	if sockets, e := vzSockets(key); e == nil {
		if e = os.RemoveAll(sockets); e != nil {
			return e
		}
	}
	return os.RemoveAll(b.dir(key))
}
func (b *VZBackend) Inspect(_ context.Context, key string) (driver.Instance, error) {
	t, err := b.load(key)
	if err != nil || t.Instance.State != taskstate.Running && t.Instance.State != taskstate.Starting {
		return t.Instance, err
	}
	f, err := vzWriter(b.dir(key))
	if errors.Is(err, unix.EWOULDBLOCK) {
		return t.Instance, nil
	}
	if err != nil {
		return t.Instance, err
	}
	defer f.Close()
	t, err = b.load(key)
	if err == nil && (t.Instance.State == taskstate.Running || t.Instance.State == taskstate.Starting) {
		t.Instance.State = taskstate.Faulted
		err = saveVZ(b.dir(key), t)
	}
	return t.Instance, err
}
func (b *VZBackend) List(ctx context.Context) ([]driver.Instance, error) {
	entries, err := os.ReadDir(filepath.Join(b.root, "vz"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []driver.Instance
	for _, entry := range entries {
		if !id.Valid(entry.Name()) {
			continue
		}
		v, err := b.Inspect(ctx, entry.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}
func (b *VZBackend) Install(ctx context.Context, key string, packages []string) (rpc.Result, error) {
	return b.Call(ctx, key, rpc.Request{Op: rpc.OpInstall, Args: packages})
}

func (b *VZBackend) Call(ctx context.Context, key string, r rpc.Request) (rpc.Result, error) {
	if !id.Valid(key) {
		return rpc.Result{}, errors.New("invalid sandbox ID")
	}
	lock, err := branchLock(ctx, b.dir(key), !r.IsWorkspace())
	if err != nil {
		return rpc.Result{}, err
	}
	defer lock.Close()
	t, err := b.load(key)
	if err != nil {
		return rpc.Result{}, err
	}
	if t.Instance.State != taskstate.Running {
		return rpc.Result{}, errors.New("VZ sandbox is not running")
	}
	if r.Op == rpc.OpInstall {
		if !t.Instance.Spec.AllowPackageInstall {
			return rpc.Result{}, errors.New("package installation is disabled")
		}
		if err := rpc.ValidatePackages(r.Args); err != nil {
			return rpc.Result{}, err
		}
	} else if err := r.ValidateTool(); err != nil {
		return rpc.Result{}, err
	}
	taskDir := b.dir(key)
	switch r.Op {
	case rpc.OpLog, rpc.OpLogs:
		return rpc.ExecutionLogs(taskDir, r)
	case rpc.OpTree:
		r.TreeDeny = nil
		if t.Instance.Spec.Policy != nil {
			r.TreeDeny = t.Instance.Spec.Policy.DenyRead
		}
	case rpc.OpExec, rpc.OpProcessStart:
		r.Env = append(append([]string(nil), t.Instance.Spec.Env...), r.Env...)
		if r.WorkingDir == "" {
			r.WorkingDir = t.Instance.Spec.WorkingDir
		}
		if err := t.Instance.Spec.Policy.CheckEnv(r.Env); err != nil {
			return rpc.Result{}, err
		}
	}
	dir, err := vzSockets(key)
	if err != nil {
		return rpc.Result{}, err
	}
	client := rpc.Local(filepath.Join(dir, "guest.sock"))
	if r.Op == rpc.OpExec {
		return rpc.RecordExec(taskDir, func() (rpc.Result, error) { return client.Call(ctx, r) })
	}
	return client.Call(ctx, r)
}
func (b *VZBackend) RunJob(ctx context.Context, s driver.Spec, streams driver.JobIO) (code int, err error) {
	s.Mode = driver.ModeJob
	v, err := b.Create(ctx, s)
	if err != nil {
		return -1, err
	}
	defer func() { err = errors.Join(err, b.Remove(context.WithoutCancel(ctx), v.ID, true)) }()
	if err := b.Start(ctx, v.ID); err != nil {
		return -1, err
	}
	dir, err := vzSockets(v.ID)
	if err != nil {
		return -1, err
	}
	return rpc.Local(filepath.Join(dir, "guest.sock")).Stage().Run(ctx, rpc.StageCommand{Args: v.Spec.Args, Stdin: streams.Stdin, Env: s.Env, WorkingDir: s.WorkingDir, Timeout: s.TimeoutSec}, streams.WorkspaceDir, streams.Stdout, streams.Stderr)
}

type VZBoot struct {
	Kernel, Args    string
	CPUs, MemoryMiB int
	Disks           []string
}
type VZMachine interface {
	Dial(uint32) (net.Conn, error)
	Listen(uint32) (net.Listener, error)
	Done() <-chan error
	Close() error
}

func vzWriter(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "writer.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("VZ disk already has a writer: %w", err)
	}
	return f, nil
}
func SuperviseVZ(config, root, key, sockets string, ready *os.File, launch func(VZBoot) (VZMachine, error)) (err error) {
	var once sync.Once
	notify := func(msg string) { once.Do(func() { _ = json.NewEncoder(ready).Encode(msg); ready.Close() }) }
	defer func() {
		if err != nil {
			notify(err.Error())
		}
	}()
	b, err := OpenVZ(config, root, "")
	if err != nil {
		return err
	}
	if !id.Valid(key) {
		return errors.New("invalid VZ sandbox ID")
	}
	dir := b.dir(key)
	lock, err := vzWriter(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	t, err := b.load(key)
	if err != nil {
		return err
	}
	if t.Instance.State != taskstate.Stopped {
		return errors.New("VZ sandbox must be stopped before boot")
	}
	_ = os.RemoveAll(sockets)
	if err := os.Mkdir(sockets, 0700); err != nil {
		return err
	}
	var cleanupSockets sync.Once
	var socketErr error
	cleanup := func() { cleanupSockets.Do(func() { socketErr = os.RemoveAll(sockets) }) }
	defer cleanup()
	disk, err := os.OpenFile(filepath.Join(dir, "root.ext4"), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer disk.Close()
	t.Instance.State = taskstate.Starting
	if err := saveVZ(dir, t); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			t.Instance.State = taskstate.Faulted
			err = errors.Join(err, saveVZ(dir, t))
		}
	}()
	spec := t.Instance.Spec
	boot := VZBoot{b.config.Kernel, "console=hvc0 root=/dev/vda rw rootwait reboot=k panic=1 init=/usr/local/bin/basalt-guest random.trust_cpu=on", int(spec.CPUs), spec.MemoryMiB, []string{disk.Name()}}
	if t.ImageDisk != "" {
		boot.Disks = append(boot.Disks, filepath.Join(dir, t.ImageDisk))
	}
	if spec.WritableRoot {
		boot.Args += " basalt.writable-root=1"
	}
	if spec.AllowPackageInstall {
		boot.Args += " basalt.package-install=1"
	}
	if spec.Network == driver.NetEgress {
		boot.Args += " basalt.egress=1"
	}
	vm, err := launch(boot)
	if err != nil {
		return err
	}
	defer vm.Close()
	var ca []byte
	if spec.Network == driver.NetEgress {
		var deny []netip.Prefix
		for _, raw := range b.config.DenyCIDRs {
			pfx, e := netip.ParsePrefix(raw)
			if e != nil {
				return fmt.Errorf("invalid VZ deny_cidrs %q: %w", raw, e)
			}
			deny = append(deny, pfx)
		}
		p := &egress.Policy{Deny: deny, Protected: append([]string(nil), b.config.ProtectedHosts...)}
		ca, err = p.Configure(spec.Policy, spec.Tenant, spec.Owner)
		if err != nil {
			return err
		}
		l, err := vm.Listen(rpc.ProxyPort)
		if err != nil {
			return err
		}
		defer l.Close()
		proxy := egress.NewServer(context.Background(), p)
		defer proxy.Close()
		go proxy.Serve(l)
	}
	guest := rpc.NewClient(func(context.Context) (net.Conn, error) { return vm.Dial(rpc.AgentPort) })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		res, e := guest.Call(ctx, rpc.Request{Op: rpc.OpHealth})
		if e == nil && string(res.Data) == rpc.Sealed {
			break
		}
		select {
		case <-ctx.Done():
			return errors.New("VZ guest did not confirm sealed PID 1")
		case <-vm.Done():
			return errors.New("VZ guest exited during boot")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if spec.Policy != nil {
		data, err := json.Marshal(rpc.GuestPolicy{Policy: spec.Policy, CA: ca})
		if err != nil {
			return err
		}
		if _, err = guest.Call(ctx, rpc.Request{Op: rpc.OpPolicy, Data: data}); err != nil {
			return err
		}
	}
	tools, err := netutil.PrivateListener(filepath.Join(sockets, "guest.sock"), -1)
	if err != nil {
		return err
	}
	defer tools.Close()
	go netutil.Forward(tools, func() (net.Conn, error) { return vm.Dial(rpc.AgentPort) })
	ctrl, err := netutil.PrivateListener(filepath.Join(sockets, "control.sock"), -1)
	if err != nil {
		return err
	}
	defer ctrl.Close()
	stops := make(chan chan error)
	srv := rpc.Serve(ctrl, func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
		if r.Op != rpc.OpShutdown {
			return rpc.Result{}, rpc.ErrUnknownTool
		}
		reply := make(chan error, 1)
		select {
		case stops <- reply:
		case <-ctx.Done():
			return rpc.Result{}, ctx.Err()
		}
		select {
		case err := <-reply:
			return rpc.Result{}, err
		case <-ctx.Done():
			return rpc.Result{}, ctx.Err()
		}
	}, nil)
	defer func() {
		ctx, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		srv.Shutdown(ctx)
	}()
	t.Instance.State = taskstate.Running
	if err := saveVZ(dir, t); err != nil {
		return err
	}
	notify("")
	select {
	case reply := <-stops:
		defer func() { reply <- err }()
		tools.Close()
		shutdown, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		res, err := guest.Call(shutdown, rpc.Request{Op: rpc.OpShutdown})
		if err != nil {
			return err
		}
		if res.Stdout != rpc.Sealed {
			return errors.New("missing VZ disk seal receipt")
		}
		select {
		case err := <-vm.Done():
			if err != nil {
				return err
			}
		case <-shutdown.Done():
			return shutdown.Err()
		}
	case <-vm.Done():
		return errors.New("VZ machine exited without clean shutdown")
	}
	if err = disk.Sync(); err != nil {
		return err
	}
	t.Instance.State = taskstate.Stopped
	if err = saveVZ(dir, t); err != nil {
		return err
	}
	// Release the disk before acknowledging the stop. Socket files belong to
	// this generation and are removed while it still has exclusive ownership.
	tools.Close()
	ctrl.Close()
	cleanup()
	if socketErr != nil {
		return socketErr
	}
	return lock.Close()
}
