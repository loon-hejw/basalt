package cluster

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver/microvm"
	"golang.org/x/sys/unix"
)

func TestWorkerDiscardsClaimThatFinishesStartingOnNFS(t *testing.T) {
	for _, tc := range []struct {
		name         string
		missedSocket bool
	}{{"socket not ready", true}, {"stop completes during boot", false}} {
		t.Run(tc.name, func(t *testing.T) {
			mount := os.Getenv("BASALT_TEST_FORK_NFS")
			if mount == "" {
				t.Skip("requires a scratch NFS mount")
			}
			cfg, key := microvm.Config{Profiles: map[string]microvm.Profile{"nfs": {Kind: "nfs", Mount: mount}}}, mustVal(id.New())(t)
			dir := filepath.Join(mount, key)
			must(t, os.Mkdir(dir, 0700))
			defer os.RemoveAll(dir)
			task := Task{ID: key, Tenant: "tenant", Owner: "claimant", Deleting: true, Spec: Spec{Kind: "session", Storage: "nfs", CPUs: 1, Memory: 512, Disk: 2}}
			spec := task.workload()
			disk := microvm.Task{ID: key, Spec: &spec, ClusterManaged: true, Binding: true, State: taskstate.Starting, Host: "booting-node", Storage: "nfs", CPUs: 1, Memory: 512, Disk: 2}
			save := func() error { return safefs.WriteJSON(dir, "task.json", disk) }
			must(t, save())
			writer := mustVal(os.Create(filepath.Join(dir, "writer.lock")))(t)
			defer writer.Close()
			must(t, unix.Flock(int(writer.Fd()), unix.LOCK_EX))
			w, stops := worker{host: cfg, disks: cfg, hostname: disk.Host, ready: func(string) bool { return true }}, 0
			w.stop = func(context.Context, string) error {
				stops++
				if stops == 1 {
					disk.State, disk.Binding = taskstate.Running, false
					if err := save(); err != nil {
						return err
					}
					if tc.missedSocket {
						return os.ErrNotExist
					}
				}
				disk.State, disk.Host = taskstate.Stopped, ""
				return errors.Join(save(), writer.Close())
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			out, wantStops := w.apply(ctx, command{Task: task, Op: bindClaim}), 1
			if tc.missedSocket {
				wantStops++
			}
			check(t, stops == wantStops && out.Error == "" && out.State == taskstate.Absent, out, stops)
		})
	}
}

type stoppedDisks struct {
	workerDisks
	disk    *microvm.Task
	removed bool
}

func (d *stoppedDisks) Inspect(string, string) (*microvm.Task, error) { return d.disk, nil }
func (d *stoppedDisks) Remove(context.Context, string) error         { d.removed, d.disk = true, nil; return nil }

func TestWorkerVerifiesDiskBeforeRemoval(t *testing.T) {
	task := Task{ID: "fixture", Spec: Spec{Storage: "nfs", CPUs: 1, Memory: 512, Disk: 2}}
	disk := &microvm.Task{ClusterManaged: true, State: taskstate.Stopped, Storage: "nfs", CPUs: 1, Memory: 512, Disk: 2}
	disks := &stoppedDisks{disk: disk}
	w, cmd := worker{disks: disks}, command{Op: opRemove, Task: task}
	disk.Memory = 256
	o := w.apply(t.Context(), cmd)
	check(t, o.State == taskstate.Unknown && o.Error != "" && !disks.removed, "mismatched manifest:", o)
	disk.Memory = 512
	o = w.apply(t.Context(), cmd)
	check(t, o.State == taskstate.Absent && o.Error == "" && disks.removed, "verified removal:", o)
}
