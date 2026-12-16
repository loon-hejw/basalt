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
	t.Run("socket not ready", func(t *testing.T) { testCancelStartingClaim(t, true) })
	t.Run("stop completes during boot", func(t *testing.T) { testCancelStartingClaim(t, false) })
}

func testCancelStartingClaim(t *testing.T, missedSocket bool) {
	t.Helper()
	mount := os.Getenv("BASALT_TEST_FORK_NFS")
	if mount == "" {
		t.Skip("requires a scratch NFS mount")
	}
	cfg := microvm.Config{Profiles: map[string]microvm.Profile{"nfs": {Kind: "nfs", Mount: mount}}}
	key, err := id.New()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(mount, key)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	task := Task{ID: key, Tenant: "tenant", Owner: "claimant", Deleting: true, Spec: Spec{Kind: "session", Storage: "nfs", CPUs: 1, Memory: 512, Disk: 2}}
	spec := task.workload()
	disk := microvm.Task{ID: key, Spec: &spec, ClusterManaged: true, Binding: true, State: taskstate.Starting, Host: "booting-node", Storage: "nfs", CPUs: 1, Memory: 512, Disk: 2}
	save := func() error { return safefs.WriteJSON(dir, "task.json", disk) }
	if err := save(); err != nil {
		t.Fatal(err)
	}
	writer, err := os.Create(filepath.Join(dir, "writer.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := unix.Flock(int(writer.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	w := worker{host: cfg, disks: cfg, hostname: disk.Host, ready: func(string) bool { return true }}
	stops := 0
	w.stop = func(context.Context, string) error {
		stops++
		if stops == 1 {
			// Boot publishes the bound identity while the first Stop is connecting.
			disk.State, disk.Binding = taskstate.Running, false
			if err := save(); err != nil {
				return err
			}
			if missedSocket {
				return os.ErrNotExist
			}
		}
		disk.State, disk.Host = taskstate.Stopped, ""
		return errors.Join(save(), writer.Close())
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out := w.apply(ctx, command{Task: task, Op: bindClaim})
	wantStops := 1
	if missedSocket {
		wantStops++
	}
	if stops != wantStops || out.Error != "" || out.State != taskstate.Absent {
		t.Fatalf("cancelled claim: %+v after %d stops", out, stops)
	}
}

type stoppedDisks struct {
	workerDisks
	disk    *microvm.Task
	removed bool
}

func (d *stoppedDisks) Inspect(string, string) (*microvm.Task, error) { return d.disk, nil }

func (d *stoppedDisks) Remove(context.Context, string) error {
	d.removed = true
	d.disk = nil
	return nil
}

func TestWorkerVerifiesDiskBeforeRemoval(t *testing.T) {
	task := Task{ID: "fixture", Spec: Spec{Storage: "nfs", CPUs: 1, Memory: 512, Disk: 2}}
	disk := &microvm.Task{ClusterManaged: true, State: taskstate.Stopped, Storage: "nfs", CPUs: 1, Memory: 512, Disk: 2}
	disks := &stoppedDisks{disk: disk}
	w := worker{disks: disks}
	disk.Memory = 256
	cmd := command{Op: opRemove, Task: task}
	if o := w.apply(t.Context(), cmd); o.State != taskstate.Unknown || o.Error == "" || disks.removed {
		t.Fatalf("mismatched manifest: %+v", o)
	}
	disk.Memory = 512
	if o := w.apply(t.Context(), cmd); o.State != taskstate.Absent || o.Error != "" || !disks.removed {
		t.Fatalf("verified removal: %+v", o)
	}
}
