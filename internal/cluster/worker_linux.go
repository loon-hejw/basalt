package cluster

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/cdi"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/driver/microvm"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

type workerDisks interface {
	Inspect(string, string) (*microvm.Task, error)
	CreateAssigned(string, string, int, int, int, *workspace.Ref) (microvm.Task, error)
	Start(string) error
	Remove(context.Context, string) error
	FinishRemoval(context.Context, string, string) error
}

type worker struct {
	disks            workerDisks
	stop             func(context.Context, string) error
	ready            func(string) bool
	cfg              WorkerConfig
	host             microvm.Config
	kernel, hostname string
	backend          *microvm.Backend
}

func defaultDrivers(cfg WorkerConfig) []string {
	names := []string{driver.Container}
	if os.Geteuid() == 0 && microvm.KVM() == nil {
		path := cfg.VMConfig
		if path == "" {
			path = os.Getenv("BASALT_VM_CONFIG")
		}
		if path == "" {
			path = microvm.ConfigPath
		}
		if _, err := os.Stat(path); err == nil {
			names = append(names, driver.MicroVM)
		}
	}
	return names
}

func openVM(cfg WorkerConfig, opts local.Options) (nodeBackend, error) {
	if os.Geteuid() != 0 {
		return nil, errors.New("microVM worker requires root")
	}
	if err := microvm.KVM(); err != nil {
		return nil, err
	}
	b, err := local.Open(driver.MicroVM, opts)
	if err != nil {
		return nil, err
	}
	vm := b.(*microvm.Backend)
	vm.Managed = true
	digest, err := vm.Config.KernelDigest()
	if err != nil {
		return nil, err
	}
	hostname, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	return &worker{cfg: cfg, host: vm.Config, disks: vm.Config, backend: vm, stop: microvm.StopContext, ready: socketReady, kernel: digest, hostname: hostname}, nil
}

func hostCapacity(cfg WorkerConfig) (Report, error) {
	var sys unix.Sysinfo_t
	if err := unix.Sysinfo(&sys); err != nil {
		return Report{}, err
	}
	r := Report{Arch: runtime.GOARCH, CPUs: min(cfg.CPUs, runtime.NumCPU()), Memory: min(cfg.Memory, int(sys.Totalram*uint64(sys.Unit)>>20)), StartSlots: cfg.StartSlots, Live: []string{}}
	mem, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return r, err
	}
	for line := range strings.SplitSeq(string(mem), "\n") {
		if strings.HasPrefix(line, "MemAvailable:") {
			var kib int
			fmt.Sscanf(line, "MemAvailable: %d", &kib)
			r.AvailableMemory = kib / 1024
			break
		}
	}
	if reg, err := cdi.Load(); err == nil {
		r.GPUs = reg.GPUCount()
	}
	return r, nil
}

func (w *worker) describe(r *Report) error {
	profiles := []string{}
	for name := range w.host.Profiles {
		mount, err := w.host.Open(name)
		if err != nil {
			continue
		}
		mount.Close()
		profiles = append(profiles, name)
	}
	slices.Sort(profiles)
	r.Runtime = "firecracker"
	r.Kernel = w.kernel
	r.Template = w.host.TemplateVersion
	r.Profiles = profiles
	writable := w.host.GuestInit && w.host.GuestWritableRoot
	r.Backends[driver.MicroVM] = Offer{Processes: w.host.GuestInit, WritableRoot: writable, PackageInstall: writable, Isolation: "firecracker", Fork: true, CacheMounts: w.host.GuestInit, WarmClaims: true, Policy: w.host.GuestInit, Arch: r.Arch, Profiles: profiles, Template: r.Template, OCI: true, Offline: true, Stages: true}
	offer := r.Backends[driver.MicroVM]
	offer.MemorySnapshot = w.host.GuestInit
	offer.Preview = w.host.GuestInit
	r.Backends[driver.MicroVM] = offer
	dirs, err := os.ReadDir(netutil.RunDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, d := range dirs {
		id := d.Name()
		if !taskid.Valid(id) {
			continue
		}
		s, t, err := w.host.Find(id)
		if err != nil {
			continue
		}
		s.Close()
		if t.Host != w.hostname {
			continue
		}
		if !t.ClusterManaged {
			r.CPUs = max(0, r.CPUs-t.CPUs)
			r.Memory = max(0, r.Memory-t.Memory)
			continue
		}
		if t.State == taskstate.Running && w.ready(id) {
			r.Live = append(r.Live, id)
		}
	}
	return nil
}

func (w *worker) servePreview(out http.ResponseWriter, r *http.Request, id string, port int) {
	st, t, err := w.host.Find(id)
	if err != nil {
		http.Error(out, "preview target unavailable", http.StatusConflict)
		return
	}
	st.Close()
	if !t.ClusterManaged || t.Host != w.hostname || t.State != taskstate.Running || !allowsLocalPreview(t.Spec, r, port) {
		http.Error(out, "preview target denied", http.StatusForbidden)
		return
	}
	transport := w.host.PreviewTransport(id)
	forwardGuestPreview(out, r, port, transport)
}

func (w *worker) stage(rw http.ResponseWriter, r *http.Request, id string, store filetree.BlobStore, limit int64) {
	st, t, err := w.host.Find(id)
	if err != nil {
		http.Error(rw, "unknown stage", 404)
		return
	}
	st.Close()
	if !t.ClusterManaged || t.Host != w.hostname || t.State != taskstate.Running || t.Spec == nil || t.Spec.Mode != driver.ModeJob || t.Workspace != nil || t.Spec.Workspace != nil {
		http.Error(rw, "stage unavailable", 409)
		return
	}
	path, err := netutil.ToolsSocket(id)
	if err != nil {
		http.Error(rw, err.Error(), 400)
		return
	}
	forward := rpc.Local(path).Stage().Forward
	if store != "" {
		rpc.ServeStageDelta(rw, r, store, min(limit, int64(t.Disk)<<30), "", http.HandlerFunc(forward))
		return
	}
	forward(rw, r)
}

func socketReady(id string) bool {
	path, err := netutil.ToolsSocket(id)
	if err != nil {
		return false
	}
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func (w *worker) inspect(t Task) (string, error) {
	m, err := w.disks.Inspect(t.Spec.Storage, t.ID)
	if err != nil {
		return taskstate.Unknown, err
	}
	if m == nil {
		return taskstate.Absent, nil
	}
	if !m.ClusterManaged || m.Arch != t.Arch || m.KernelSHA != t.Kernel || m.TemplateVersion != t.Template || m.Storage != t.Spec.Storage ||
		float64(m.CPUs) != t.Spec.CPUs || m.Memory != t.Spec.Memory || m.Disk != t.Spec.Disk {
		return taskstate.Unknown, errors.New("disk manifest differs from assignment")
	}
	if m.Spec != nil && (m.Spec.Policy.Digest() != t.Spec.Policy.Digest() || m.Spec.WritableRoot != t.Spec.WritableRoot || m.Spec.AllowPackageInstall != t.Spec.AllowPackageInstall || m.Spec.Image != t.Spec.Image || m.Spec.Tenant != t.Tenant || m.Spec.Owner != t.Owner || m.Spec.Network != t.Spec.Network || m.Spec.Mode != t.workload().Mode) || m.Spec == nil && (t.Spec.Image != "" || t.Spec.Kind == "stage") {
		return taskstate.Unknown, errors.New("workload differs from assignment")
	}
	if t.Spec.Workspace != "" {
		ref := workspace.Ref{Tenant: t.Tenant, Owner: t.Owner, Name: t.Spec.Workspace}
		if m.Workspace == nil || *m.Workspace != ref {
			return taskstate.Unknown, errors.New("workspace binding differs from assignment")
		}
	} else if m.Workspace != nil {
		return taskstate.Unknown, errors.New("unexpected workspace binding")
	}
	if m.State == taskstate.Running || m.State == taskstate.Starting || m.State == taskstate.Resuming {
		if m.Host != w.hostname {
			return taskstate.Unknown, errors.New("disk has another writer")
		}
		if m.State == taskstate.Running && !w.ready(t.ID) {
			return taskstate.Unknown, errors.New("writer has not confirmed shutdown")
		}
	}
	return m.State, nil
}

func (w *worker) apply(ctx context.Context, c command) observation {
	t := c.Task
	if c.Op == bindClaim {
		if t.Deleting {
			if disk, e := w.host.Inspect(t.Spec.Storage, t.ID); e == nil && disk != nil && (disk.Binding || disk.State == taskstate.Faulted) {
				expected := t.workload()
				if e = driver.ApplyPolicy(&expected); e != nil {
					return observation{Error: e.Error()}
				}
				if disk.Binding && (disk.State == taskstate.Running || disk.State == taskstate.Starting) {
					if disk.Host != w.hostname || !disk.ClusterManaged || disk.Spec == nil || !reflect.DeepEqual(*disk.Spec, expected) {
						return observation{Error: "consumed VM assignment differs"}
					}
					if e = w.stop(ctx, t.ID); e != nil && !errors.Is(e, microvm.ErrAlreadyStopping) && !errors.Is(e, os.ErrNotExist) && !errors.Is(e, syscall.ECONNREFUSED) {
						return observation{Error: e.Error()}
					}
				}
				// A writer can finish booting after Stop first observed a missing socket.
				// discardBinding re-inspects the assignment and local host before stopping it.
				if e = w.host.DiscardConsumed(ctx, t.Spec.Storage, expected); e != nil && !errors.Is(e, microvm.ErrClaimRunning) {
					return observation{Error: e.Error()}
				}
			}
			out := discardBinding(ctx, t, func(_ context.Context, task Task) (string, error) { return w.inspect(task) }, w.apply)
			if out.State == taskstate.Absent && out.Error == "" {
				if e := w.disks.FinishRemoval(ctx, t.Spec.Storage, t.ID); e != nil {
					out.Error = e.Error()
				}
			}
			return out
		}
		if err := w.backend.BindWarm(ctx, t.workload()); err != nil {
			return observation{State: taskstate.Unknown, Error: err.Error()}
		}
		return w.after(t, observation{}, nil)
	}
	state, err := w.inspect(t)
	out := observation{State: state}
	if err != nil {
		out.Error = err.Error()
		return out
	}
	switch c.Op {
	case "fork":
		if c.ForkMode == "memory" || c.CheckpointID != "" {
			err = w.backend.ForkFromCheckpoint(ctx, t.ID, c.CheckpointID, c.Children)
		} else {
			err = w.backend.Fork(ctx, t.ID, c.Children)
		}
	case opCheckpoint:
		if state != taskstate.Running {
			out.Error = "checkpoint requires a running session"
			return out
		}
		info, e := microvm.CheckpointContext(ctx, t.ID, c.CheckpointID, c.CheckpointName)
		if e != nil {
			out.Error = e.Error()
			return out
		}
		out.Checkpoint = &Checkpoint{
			ID: info.ID, SandboxID: t.ID, Name: info.Name, ParentCheckpoint: info.Parent,
			Generation: info.Generation, MemorySHA256: info.MemorySHA256,
			StateSHA256: info.StateSHA256, RootSHA256: info.RootSHA256, CreatedAt: info.CreatedAt,
		}
		return out
	case opRewind:
		err = w.host.Rewind(t.ID, c.CheckpointID)
		out = w.after(t, out, err)
		if out.State == taskstate.Running && out.Error == "" {
			out.ResumeMode = "memory"
		}
		return out
	case "merge":
		var merged *workspace.Report
		merged, err = w.backend.Merge(ctx, t.ID)
		if err == nil {
			out.Result = &rpc.Result{Workspace: merged}
		}
	case opStatus:
		return out
	case opPause:
		if state == taskstate.Paused {
			return out
		}
		if state != taskstate.Running {
			out.Error = "pause requires a running session"
			return out
		}
		err = microvm.PauseContext(ctx, t.ID)
	case opResume:
		if state == taskstate.Paused {
			err = w.host.Resume(t.ID, t.AllowDiskFallback)
		}
		out = w.after(t, out, err)
		if out.State == taskstate.Running && out.Error == "" {
			disk, e := w.disks.Inspect(t.Spec.Storage, t.ID)
			if e != nil || disk == nil {
				out.Error = "cannot verify resume receipt"
			} else {
				out.ResumeMode = disk.ResumeMode
			}
		}
		return out
	case opStart:
		if state == taskstate.Running {
			return out
		}
		if state != taskstate.Stopped && (state != taskstate.Absent || t.Provisioned) {
			out.Error = "cannot start disk in state " + state
			return out
		}
		if w.kernel != t.Kernel || runtime.GOARCH != t.Arch || w.host.TemplateVersion != t.Template {
			out.Error = "incompatible worker"
			return out
		}
		if state == taskstate.Absent {
			begin := time.Now()
			_, err = w.backend.Create(ctx, t.workload())
			out.DiskMS = time.Since(begin).Milliseconds()
		}
		if err == nil {
			begin := time.Now()
			err = w.disks.Start(t.ID)
			out.BootMS = time.Since(begin).Milliseconds()
		}
	case opStop:
		if state == taskstate.Stopped {
			return out
		}
		if state == taskstate.Running {
			err = w.stop(ctx, t.ID)
		} else {
			err = fmt.Errorf("cannot stop disk in state %s", state)
		}
	case opRemove:
		if state == taskstate.Absent {
			if err := w.disks.FinishRemoval(ctx, t.Spec.Storage, t.ID); err != nil {
				out.Error = err.Error()
			}
			return out
		}
		if state == taskstate.Stopped || state == taskstate.Paused {
			err = w.disks.Remove(ctx, t.ID)
		} else {
			err = fmt.Errorf("cannot remove disk in state %s", state)
		}
	case opCall:
		if state != taskstate.Running {
			out.Error = "sandbox is " + state
			return out
		}
		if c.Tool.Op == rpc.OpInstall {
			if !t.Spec.AllowPackageInstall {
				out.Error = "package installation is disabled"
				return out
			}
			var result rpc.Result
			result, err = w.backend.Install(ctx, t.ID, c.Tool.Args)
			if err == nil {
				out.Result = &result
			}
		} else if err = c.Tool.ValidateTool(); err == nil {
			path, _ := netutil.ToolsSocket(t.ID)
			var result rpc.Result
			result, err = rpc.Local(path).Call(ctx, c.Tool)
			if err == nil {
				out.Result = &result
			}
		}
		if err != nil {
			out.Error = err.Error()
		}
		return out
	default:
		out.Error = "unknown worker operation"
		return out
	}
	return w.after(t, out, err)
}

func (w *worker) after(t Task, out observation, operationErr error) observation {
	state, err := w.inspect(t)
	out.State = state
	if err = errors.Join(operationErr, err); err != nil {
		out.Error = err.Error()
	}
	return out
}

func (w *worker) forkFiles(out http.ResponseWriter, r *http.Request, id string) {
	err := w.backend.WithForkView(r.Context(), id, func(v workspace.View, base string) { serveForkFiles(out, r, v, base) })
	if err != nil {
		http.Error(out, err.Error(), 409)
	}
}
