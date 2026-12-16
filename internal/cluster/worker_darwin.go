//go:build darwin

package cluster

import (
	"context"
	"errors"
	"fmt"
	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver/microvm"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"time"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/local"
	"golang.org/x/sys/unix"
)

type vzWorker struct {
	b      *microvm.VZBackend
	kernel string
}

func defaultDrivers(cfg WorkerConfig) []string {
	names := []string{driver.Native}
	if runtime.GOARCH == "arm64" {
		hasVZ := cfg.VMConfig != "" || os.Getenv("BASALT_VM_CONFIG") != ""
		if !hasVZ {
			if dir, err := os.UserConfigDir(); err == nil {
				if _, err := os.Stat(filepath.Join(dir, "basalt", "vz.json")); err == nil {
					hasVZ = true
				}
			}
		}
		if hasVZ {
			names = append(names, driver.MicroVM)
		}
	}
	return names
}
func openVM(cfg WorkerConfig, opts local.Options) (nodeBackend, error) {
	root, err := opts.Root()
	if err != nil {
		return nil, err
	}
	b, err := microvm.OpenVZ(cfg.VMConfig, root, opts.Executable)
	if err != nil {
		return nil, err
	}
	if err = b.Doctor(context.Background()); err != nil {
		return nil, err
	}
	kernel, err := b.KernelDigest()
	if err != nil {
		return nil, err
	}
	return &vzWorker{b, kernel}, nil
}
func (w *vzWorker) describe(r *Report) error {
	r.Runtime, r.Kernel, r.Template, r.Profiles = "vz", w.kernel, w.b.TemplateVersion(), []string{"local"}
	r.Backends[driver.MicroVM] = Offer{Arch: r.Arch, Profiles: r.Profiles, Template: r.Template, Isolation: "vz", WritableRoot: true, PackageInstall: true, Fork: true, Processes: true, Preview: true, Policy: true, OCI: true, Offline: true, Stages: true}
	tasks, err := w.b.List(context.Background())
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if t.State != taskstate.Running {
			continue
		}
		if t.Spec.Tenant != "" {
			r.Live = append(r.Live, t.ID)
		} else {
			r.CPUs = max(0, r.CPUs-int(t.Spec.CPUs))
			r.Memory = max(0, r.Memory-t.Spec.MemoryMiB)
		}
	}
	return nil
}
func (w *vzWorker) inspect(ctx context.Context, t Task) (string, error) {
	v, err := w.b.Inspect(ctx, t.ID)
	if errors.Is(err, os.ErrNotExist) {
		return taskstate.Absent, nil
	}
	if err != nil {
		return taskstate.Unknown, err
	}
	want := t.workload().WithDefaults()
	if len(want.Args) == 0 && want.Mode == driver.ModeJob && want.Image != "" {
		want.Args = v.Spec.Args
	}
	if !reflect.DeepEqual(want, v.Spec) {
		return taskstate.Unknown, errors.New("VZ workload differs from assignment")
	}
	return v.State, nil
}
func (w *vzWorker) apply(ctx context.Context, c command) observation {
	t := c.Task
	state, err := w.inspect(ctx, t)
	out := observation{State: state}
	if err != nil {
		out.Error = err.Error()
		return out
	}
	switch c.Op {
	case opStatus:
		return out
	case opStart:
		if state == taskstate.Running {
			return out
		}
		if state == taskstate.Absent {
			if t.Provisioned {
				err = errors.New("assigned local VZ disk is absent")
				break
			}
			begin := time.Now()
			_, err = w.b.Create(ctx, t.workload())
			out.DiskMS = time.Since(begin).Milliseconds()
		}
		if err == nil {
			begin := time.Now()
			err = w.b.Start(ctx, t.ID)
			out.BootMS = time.Since(begin).Milliseconds()
		}
	case opStop:
		if state == taskstate.Running {
			err = w.b.Stop(ctx, t.ID)
		}
	case opRemove:
		if state != taskstate.Absent {
			err = w.b.Remove(ctx, t.ID, false)
		}
	case opCall:
		var v rpc.Result
		v, err = w.b.Call(ctx, t.ID, c.Tool)
		if err == nil {
			out.Result = &v
		}
	case "fork":
		err = w.b.Fork(ctx, t.ID, c.Children)
	case "merge":
		var r *workspace.Report
		r, err = w.b.Merge(ctx, t.ID)
		if err == nil {
			out.Result = &rpc.Result{Workspace: r}
		}
	default:
		err = fmt.Errorf("unsupported VZ worker operation %q", c.Op)
	}
	var observe error
	out.State, observe = w.inspect(ctx, t)
	if err = errors.Join(err, observe); err != nil {
		out.Error = err.Error()
	}
	return out
}
func (w *vzWorker) forkFiles(out http.ResponseWriter, r *http.Request, key string) {
	err := w.b.WithForkView(r.Context(), key, func(v workspace.View, base string) { serveForkFiles(out, r, v, base) })
	if err != nil {
		http.Error(out, err.Error(), 409)
	}
}
func (w *vzWorker) stage(out http.ResponseWriter, r *http.Request, key string, store filetree.BlobStore, limit int64) {
	t, err := w.b.Inspect(r.Context(), key)
	if err != nil || t.State != taskstate.Running || t.Spec.Tenant == "" || t.Spec.Mode != driver.ModeJob {
		http.Error(out, "stage unavailable", 409)
		return
	}
	p, err := w.b.GuestSocket(key)
	if err != nil {
		http.Error(out, err.Error(), 409)
		return
	}
	forward := rpc.Local(p).Stage().Forward
	if store != "" {
		rpc.ServeStageDelta(out, r, store, min(limit, int64(t.Spec.DiskGiB)<<30), "", http.HandlerFunc(forward))
		return
	}
	forward(out, r)
}
func (w *vzWorker) servePreview(out http.ResponseWriter, r *http.Request, key string, port int) {
	t, err := w.b.Inspect(r.Context(), key)
	if err != nil || t.State != taskstate.Running || !allowsLocalPreview(&t.Spec, r, port) {
		http.Error(out, "preview target denied", http.StatusForbidden)
		return
	}
	forwardGuestPreview(out, r, port, w.b.PreviewTransport(key))
}
func hostCapacity(cfg WorkerConfig) (Report, error) {
	bytes, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return Report{}, err
	}
	free, err := unix.SysctlUint32("vm.page_free_count")
	if err != nil {
		return Report{}, err
	}
	return Report{AvailableMemory: int(uint64(free) * uint64(os.Getpagesize()) >> 20), Arch: runtime.GOARCH, CPUs: min(cfg.CPUs, runtime.NumCPU()), Memory: min(cfg.Memory, int(bytes>>20)), StartSlots: cfg.StartSlots, Live: []string{}}, nil
}
