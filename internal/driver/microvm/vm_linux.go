package microvm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/egress"
	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/sys/unix"
)

// The jail contains the VMM executable and /dev/kvm. /run on many Linux
// systems is mounted noexec,nodev; keep only operator sockets under /run.
const (
	defaultJailBase  = "/var/lib/basalt-sandbox/jails"
	kvmGetAPIVersion = 0xae00
	kvmAPIVersion    = 12
	vmLogLimit       = 8192
	vmmUID           = 51001
)

func KVM() error {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	version, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), kvmGetAPIVersion, 0)
	if errno != 0 {
		return errno
	}
	if version != kvmAPIVersion {
		return fmt.Errorf("unsupported KVM API %d", version)
	}
	return nil
}

type tail struct {
	mu   sync.Mutex
	data []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.data = append(t.data, p...)
	if len(t.data) > vmLogLimit {
		t.data = append([]byte{}, t.data[len(t.data)-vmLogLimit:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.data)
}

type machine struct {
	pager         *pageServer
	snapshotAPI   bool
	restore       *memoryCheckpoint
	checkpointDir string
	// Shared by the control listener and every tools listener for this machine.
	mutations      chan struct{}
	cacheSeq       uint64           // protected by mutations
	pendingDeletes []rpc.GuestCache // protected by mutations

	requireSeal bool
	ca          []byte
	image       bool
	writable    bool
	install     bool
	paths       VMPaths
	jail        string
	mounted     []string
	proxy       *egress.Server
	guest       *rpc.Client
	cmd         *exec.Cmd
	done        chan struct{}
	waitErr     error
	logs        tail
}

func newMachine(id string, paths VMPaths) *machine {
	return &machine{mutations: make(chan struct{}, 1), paths: paths, jail: filepath.Join(paths.JailBase, filepath.Base(paths.Firecracker), id, "root"), done: make(chan struct{})}
}

func (m *machine) bind(source, name string, readonly bool) error {
	dest := filepath.Join(m.jail, name)
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	f.Close()
	if err = unix.Mount(source, dest, "", unix.MS_BIND, ""); err != nil {
		return err
	}
	m.mounted = append(m.mounted, dest)
	if readonly {
		return unix.Mount("", dest, "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY, "")
	}
	return nil
}

func (m *machine) close() error {
	if m.pager != nil {
		m.pager.Close()
	}
	if m.proxy != nil {
		m.proxy.Close()
	}
	var err error
	for i := len(m.mounted) - 1; i >= 0; i-- {
		err = errors.Join(err, unix.Unmount(m.mounted[i], 0))
	}
	if err != nil {
		return err
	}
	return os.RemoveAll(filepath.Dir(m.jail))
}

func guestDial(path string) rpc.Dial {
	return func(ctx context.Context) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
		if err != nil {
			return nil, err
		}
		c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err = fmt.Fprintf(c, "CONNECT %d\n", rpc.AgentPort); err == nil {
			var line string
			line, err = bufio.NewReader(io.LimitReader(c, 80)).ReadString('\n')
			if err == nil && !strings.HasPrefix(line, "OK ") {
				err = errors.New("guest port unavailable")
			}
		}
		if err != nil {
			c.Close()
			return nil, err
		}
		c.SetDeadline(time.Time{})
		return c, nil
	}
}

func (m *machine) prepare(c Config, s *Store, t Task) error {
	if t.Arch != runtime.GOARCH {
		return fmt.Errorf("task requires architecture %s", t.Arch)
	}
	hash, err := digest(c.Kernel)
	if err != nil {
		return err
	}
	if hash != t.KernelSHA {
		return errors.New("guest kernel digest differs from task manifest")
	}
	if err = os.MkdirAll(filepath.Dir(m.jail), 0700); err != nil {
		return err
	}
	if err = os.Mkdir(m.jail, 0755); err != nil {
		return err
	}
	if err = m.bind(c.Kernel, "kernel", true); err != nil {
		return err
	}
	if err = m.bind(filepath.Join(s.task(t.ID), "root.ext4"), "root.ext4", false); err != nil {
		return err
	}
	drives := []map[string]any{{"drive_id": "rootfs", "path_on_host": "/root.ext4", "is_root_device": true, "is_read_only": false, "cache_type": "Writeback"}}
	if t.ImageKey != "" {
		m.image = true
		if err = m.bind(filepath.Join(s.task(t.ID), "image.ext4"), "image.ext4", true); err != nil {
			return err
		}
		drives = append(drives, map[string]any{"drive_id": "workload", "path_on_host": "/image.ext4", "is_root_device": false, "is_read_only": true})
	}
	m.requireSeal = t.GuestInit || t.Spec != nil && t.Spec.WritableRoot
	console := c.GuestConsole
	if console == "" {
		console = "ttyS0"
	}
	bootArgs := "console=" + console + " reboot=k panic=1 pci=off quiet random.trust_cpu=on"
	if runtime.GOARCH == "arm64" {
		bootArgs = "keep_bootcon " + bootArgs
	}
	if t.Spec != nil && t.Spec.WritableRoot {
		m.writable = true
		bootArgs += " basalt.writable-root=1"
	}
	if t.Spec != nil && t.Spec.AllowPackageInstall {
		m.install = true
		bootArgs += " basalt.package-install=1"
	}
	if t.Spec != nil && len(t.Spec.CacheMounts) > 0 {
		plan, err := cachemount.Plan(t.Spec.CacheMounts)
		if err != nil {
			return err
		}
		cacheDisk := filepath.Join(m.jail, "cache.ext4")
		if m.restore != nil {
			if err := c.copyDisk(filepath.Join(m.checkpointDir, "cache.ext4"), cacheDisk, 0660); err != nil {
				return err
			}
		} else {
			f, err := os.OpenFile(cacheDisk, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			if err = errors.Join(f.Truncate(plan.ImageBytes), f.Close()); err != nil {
				return err
			}
			if err = c.runTool("mke2fs", plan.Ext4Args(cacheDisk, 0, 0)...); err != nil {
				return err
			}
			if err = os.Chown(cacheDisk, vmmUID, vmmUID); err != nil {
				return err
			}
		}
		device := "vdb"
		if m.image {
			device = "vdc"
		}
		bootArgs += fmt.Sprintf(" basalt.cache=%s basalt.cache-bytes=%d basalt.cache-inodes=%d", device, plan.DataBytes, plan.Inodes-32)
		drives = append(drives, map[string]any{"drive_id": "dependencies", "path_on_host": "/cache.ext4", "is_root_device": false, "is_read_only": false})
	}
	if t.GuestInit {
		bootArgs += " init=/usr/local/bin/basalt-guest"
	}
	egressEnabled := t.Spec != nil && t.Spec.Network == "egress"
	if egressEnabled {
		bootArgs += " basalt.egress=1"
	}
	config := map[string]any{
		"boot-source":    map[string]any{"kernel_image_path": "/kernel", "boot_args": bootArgs},
		"machine-config": map[string]any{"vcpu_count": t.CPUs, "mem_size_mib": t.Memory},
		"drives":         drives,
		"vsock":          map[string]any{"guest_cid": 3, "uds_path": "/v.sock"},
	}
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	configPath := filepath.Join(m.jail, "vm.json")
	if err = os.WriteFile(configPath, data, 0600); err != nil {
		return err
	}
	// An operator can use umask 077 for the credential catalog. Grant the
	// unprivileged VMM read access to its own generated configuration explicitly.
	if err = os.Chown(configPath, -1, vmmUID); err != nil {
		return err
	}
	if err = os.Chmod(configPath, 0440); err != nil {
		return err
	}
	if err = os.Chown(m.jail, vmmUID, vmmUID); err != nil {
		return err
	}
	m.guest = rpc.NewClient(guestDial(filepath.Join(m.jail, "v.sock")))
	return m.startProxy(c, t)
}

func (m *machine) startProxy(c Config, t Task) error {
	sock := filepath.Join(m.jail, "v.sock")
	egressEnabled := t.Spec != nil && t.Spec.Network == "egress"
	if !egressEnabled {
		return nil
	}
	l, err := netutil.PrivateListener(fmt.Sprintf("%s_%d", sock, rpc.ProxyPort), vmmUID)
	if err != nil {
		return err
	}
	policy := egress.Policy{Deny: c.Deny}
	ca, err := policy.Configure(t.Spec.Policy, t.Spec.Tenant, t.Spec.Owner)
	if err != nil {
		l.Close()
		return err
	}
	m.ca = ca
	for _, profile := range c.Profiles {
		policy.Protected = append(policy.Protected, profile.ProtectedHosts...)
		if p := profile.WorkspaceStorage; p != nil && p.Endpoint != "" {
			u, _ := url.Parse(p.Endpoint) // LoadConfig validates the endpoint.
			policy.Protected = append(policy.Protected, u.Hostname())
		}
	}
	m.proxy = egress.NewServer(context.Background(), &policy)
	go m.proxy.Serve(l)
	return nil
}

func (m *machine) launch(id string) error {
	args := []string{
		"--id", id, "--exec-file", m.paths.Firecracker,
		"--uid", strconv.Itoa(vmmUID), "--gid", strconv.Itoa(vmmUID),
		"--chroot-base-dir", m.paths.JailBase, "--cgroup-version", "2",
		"--"}
	if m.snapshotAPI {
		args = append(args, "--api-sock", "/api.sock")
	} else {
		args = append(args, "--no-api")
	}
	if m.restore == nil {
		args = append(args, "--config-file", "/vm.json")
	}
	cmd := exec.Command(m.paths.Jailer, args...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	cmd.Stdout = &m.logs
	cmd.Stderr = &m.logs
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		return err
	}
	m.cmd = cmd
	go func() { m.waitErr = cmd.Wait(); close(m.done) }()
	return nil
}

func (m *machine) boot() error {
	timeout := time.NewTimer(120 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-m.done:
			return fmt.Errorf("VM exited during boot (%v): %s", m.waitErr, m.logs.String())
		case <-timeout.C:
			return fmt.Errorf("guest readiness timed out: %s", m.logs.String())
		case <-tick.C:
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			res, err := m.guest.Call(ctx, rpc.Request{Op: rpc.OpHealth})
			cancel()
			if err == nil && m.requireSeal && string(res.Data) != rpc.Sealed {
				return errors.New("guest template must support sealed shutdown; rebuild the trusted boot disk")
			}
			if err == nil && m.writable {
				want := "ready:oci:rw"
				if m.install {
					want += ":install"
				}
				if res.Stdout != want {
					return fmt.Errorf("boot template did not acknowledge requested image capabilities, guest reported %q", res.Stdout)
				}
				return nil
			}
			if err == nil && m.image && res.Stdout == "ready" {
				return errors.New("OCI workloads require the image-capable guest agent in the trusted boot template")
			}
			if err == nil && ((!m.image && res.Stdout == "ready") || (m.image && res.Stdout == "ready:oci")) {
				return nil
			}
		}
	}
}

func (m *machine) stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), guestStopTimeout)
	defer cancel()
	res, err := m.guest.Call(ctx, rpc.Request{Op: rpc.OpShutdown})
	if err != nil {
		return fmt.Errorf("guest flush/shutdown: %w", err)
	}
	if m.requireSeal && res.Stdout != rpc.Sealed {
		return errors.New("missing root disk seal receipt")
	}
	select {
	case <-m.done:
		return m.waitErr
	case <-ctx.Done():
		return errors.New("guest shutdown timed out")
	}
}

func (m *machine) kill() {
	if m.cmd != nil {
		select {
		case <-m.done:
		default:
			_ = m.cmd.Process.Kill()
			<-m.done
		}
	}
}
