// Command containerd-shim-basalt-v2 exposes the containerd Runtime v2 task
// service. containerd owns the rootfs mounts, consoles, IO streams and reaper.
package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	api "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/manager"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/task"
	"github.com/containerd/containerd/v2/pkg/shim"
	"github.com/containerd/containerd/v2/pkg/shutdown"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
	"github.com/containerd/ttrpc"
	"google.golang.org/protobuf/types/known/anypb"
)

type service struct{ api.TTRPCTaskService }

func (s service) RegisterTTRPC(server *ttrpc.Server) error {
	api.RegisterTTRPCTaskService(server, s)
	return nil
}
func (s service) Create(ctx context.Context, r *api.CreateTaskRequest) (*api.CreateTaskResponse, error) {
	opts := new(options.Options)
	if r.Options != nil && len(r.Options.Value) > 0 {
		if err := r.Options.UnmarshalTo(opts); err != nil {
			return nil, err
		}
	}
	name := opts.BinaryName
	if name == "" {
		name = "basalt-oci"
	}
	if name != "basalt-oci" && name != "basalt-microvm-oci" {
		return nil, errors.New("unsupported basalt OCI runtime")
	}
	if opts.NoPivotRoot || r.Checkpoint != "" || r.ParentCheckpoint != "" {
		return nil, errors.New("unsupported runtime isolation options")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	opts.BinaryName = filepath.Join(filepath.Dir(exe), name)
	if _, err = os.Stat(opts.BinaryName); err != nil {
		return nil, err
	}
	opts.Root = "/run/containerd/basalt"
	r.Options, err = anypb.New(opts)
	if err != nil {
		return nil, err
	}
	return s.TTRPCTaskService.Create(ctx, r)
}
func main() {
	registry.Register(&plugin.Registration{Type: plugins.TTRPCPlugin, ID: "task", Requires: []plugin.Type{plugins.EventPlugin, plugins.InternalPlugin}, InitFn: func(ic *plugin.InitContext) (any, error) {
		pub, err := ic.GetByID(plugins.EventPlugin, "publisher")
		if err != nil {
			return nil, err
		}
		sd, err := ic.GetByID(plugins.InternalPlugin, "shutdown")
		if err != nil {
			return nil, err
		}
		impl, err := task.NewTaskService(ic.Context, pub.(shim.Publisher), sd.(shutdown.Service))
		if err != nil {
			return nil, err
		}
		return service{impl}, nil
	}})
	shim.Run(context.Background(), manager.NewShimManager("io.containerd.basalt.v2"))
}
