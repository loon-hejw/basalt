package microvm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/driver"
	"golang.org/x/sys/unix"
)

func TestCreateChecksKVMBeforeStorageAndImage(t *testing.T) {
	if KVM() == nil {
		t.Skip("host has usable KVM")
	}
	if _, err := (&Backend{}).Create(t.Context(), driver.Spec{Mode: driver.ModeSession, Image: "alpine", Storage: "nfs"}); err == nil || !strings.Contains(err.Error(), "requires KVM") {
		t.Fatal(err)
	}
}

func TestConfiguredRemoteMount(t *testing.T) {
	const nfs = "276 1 0:5 / /mnt/remote rw,relatime - nfs4 host:/export rw,vers=4.1,local_lock=none"
	for _, tc := range []struct {
		info, id, mount, kind string
		ok                    bool
	}{
		{nfs, "276", "/mnt/remote", "nfs", true},
		{nfs, "1", "/mnt/remote", "nfs", false},
		{nfs, "276", "/mnt/remote/subdir", "nfs", false},
		{nfs, "276", "/mnt/remote", "s3", false},
		{"276 1 0:5 / /mnt/remote rw - nfs4 server:/ rw,local_lock=all", "276", "/mnt/remote", "nfs", false},
		{"276 1 0:5 / /mnt/remote rw - ext4 /dev/sda rw", "276", "/mnt/remote", "nfs", false},
		{"277 1 0:5 / /mnt/jfs rw - fuse.juicefs JuiceFS:vol rw", "277", "/mnt/jfs", "s3", true},
	} {
		if (ConfiguredMount(tc.info, tc.id, tc.mount, tc.kind) == nil) != tc.ok {
			t.Errorf("%+v", tc)
		}
	}
}

func TestWriterLockAndDurableOwnership(t *testing.T) {
	const key = "123456789abcdef012345678"
	s, task := Store{path: t.TempDir()}, Task{ID: key, State: "stopped"}
	d := makeTestTask(t, &s, key, task)
	_, lock, err := s.claim(key)
	must(t, err)
	defer lock.Close()
	if _, second, e := s.claim(key); e == nil {
		second.Close()
		t.Fatal("second writer acquired lock")
	}
	task.Binding = true
	must(t, save(d, task))
	lock.Close()
	if _, f, e := s.claim(key); e == nil {
		f.Close()
		t.Fatal("consumed member was available to an ordinary writer")
	}
	task.Binding, task.State, task.Host = false, "running", "node-a"
	must(t, save(d, task))
	if _, next, e := s.claim(key); e == nil {
		next.Close()
		t.Fatal("an unclean owner's disk was acquired")
	}
}

func TestMissingMountFailsClosed(t *testing.T) {
	for _, kind := range []string{"nfs", "s3"} {
		dir := t.TempDir()
		if _, e := (Config{Profiles: map[string]Profile{kind: {Kind: kind, Mount: dir}}}).Create(kind, 1, 512, 3); e == nil {
			t.Fatalf("%s accepted local dir", kind)
		}
		if entries, e := os.ReadDir(dir); e != nil || len(entries) != 0 {
			t.Fatalf("unexpected local files: %v %v", entries, e)
		}
	}
}

func TestFlushFailureKeepsRemoteOwner(t *testing.T) { testFlushFailure(t, t.TempDir()) }

func TestMountedStorageFlushFailure(t *testing.T) {
	profile := os.Getenv("BASALT_TEST_STORAGE")
	if profile == "" {
		t.Skip("set BASALT_TEST_STORAGE to a mounted test profile")
	}
	mount := check(check(LoadConfigAt(ConfigPath, nil))(t).Open(profile))(t)
	defer mount.Close()
	dir := check(os.MkdirTemp(mount.path, ".flush-test-"))(t)
	defer os.RemoveAll(dir)
	testFlushFailure(t, dir)
}

func testFlushFailure(t *testing.T, parent string) {
	t.Helper()
	const key = "123456789abcdef012345678"
	store, task := Store{path: parent}, Task{ID: key, Host: "node-a", State: "running"}
	dir := makeTestTask(t, &store, key, task)
	disk := check(os.Create(filepath.Join(dir, "root.ext4")))(t)
	must(t, disk.Close())
	if store.finish(task, disk, nil) == nil {
		t.Fatal("failed sync reported as clean stop")
	}
	if r, err := store.load(key); err != nil || r.State != "faulted" || r.Host != "node-a" || r.Failure == "" {
		t.Fatalf("lost failed ownership: %+v, %v", r, err)
	}
	if _, lock, err := store.claim(key); err == nil {
		lock.Close()
		t.Fatal("a failed disk allowed another writer")
	}
}

func openTestNFS(t *testing.T) (Config, *Store, string, string) {
	t.Helper()
	mount := os.Getenv("BASALT_TEST_FORK_NFS")
	if mount == "" {
		t.Skip("requires a scratch NFS mount")
	}
	cfg := Config{Profiles: map[string]Profile{"nfs": {Kind: "nfs", Mount: mount}}}
	s := check(cfg.Open("nfs"))(t)
	t.Cleanup(s.Close)
	key := check(id.New())(t)
	dir := s.task(key)
	must(t, os.Mkdir(dir, 0700))
	t.Cleanup(func() { os.RemoveAll(dir) })
	return cfg, s, key, dir
}

func TestConsumedRemovalWaitsForWriterOnNFS(t *testing.T) {
	cfg, s, key, dir := openTestNFS(t)
	spec := driver.Spec{ID: key, Driver: driver.MicroVM, Tenant: "owner"}
	must(t, save(dir, Task{ID: key, Storage: "nfs", Spec: &spec, ClusterManaged: true, Binding: true, State: "stopped"}))
	writer := check(os.Create(filepath.Join(dir, "writer.lock")))(t)
	defer writer.Close()
	must(t, unix.Flock(int(writer.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	deadline, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if err := cfg.DiscardConsumed(deadline, "nfs", spec); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("discard waiting for writer: %v", err)
	}
	wait, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelWait()
	running := Task{ID: key, Storage: "nfs", Spec: &spec, ClusterManaged: true, State: "running"}
	must(t, save(dir, running))
	if err := cfg.DiscardConsumed(wait, "nfs", spec); !errors.Is(err, ErrClaimRunning) {
		t.Fatalf("running writer did not return to normal stop: %v", err)
	}
	other := spec
	other.Owner = "different"
	if err := cfg.DiscardConsumed(wait, "nfs", other); err == nil || errors.Is(err, ErrClaimRunning) {
		t.Fatalf("changed assignment signaled stop: %v", err)
	}
	running.Binding = true
	must(t, save(dir, running))
	done := make(chan error, 1)
	go func() { done <- cfg.DiscardConsumed(wait, "nfs", spec) }()
	must(t, s.retire(wait, key, writer, check(branchLock(wait, dir, false))(t)))
	must(t, <-done)
	must(t, cfg.DiscardConsumed(wait, "nfs", spec))
	if _, err := os.Stat(filepath.Join(s.path, ".removed-"+key)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired directory still present: %v", err)
	}
}

func TestRemoveWaitsForBranchOnNFS(t *testing.T) {
	cfg, s, key, dir := openTestNFS(t)
	must(t, os.WriteFile(filepath.Join(dir, "writer.lock"), nil, 0600))
	must(t, save(dir, Task{ID: key, Storage: "nfs", State: "stopped"}))
	guard := check(branchLock(t.Context(), dir, false))(t)
	deadline, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := cfg.Remove(deadline, key); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("remove waiting for branch: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cfg.Remove(t.Context(), key) }()
	select {
	case err := <-done:
		guard.Close()
		t.Fatalf("remove crossed held branch lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	must(t, guard.Close())
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer waitCancel()
	must(t, waitChan(t, waitCtx, done, "remove did not finish after branch release"))
	for _, p := range []string{dir, filepath.Join(s.path, ".removed-"+key)} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("leftover %s: %v", p, err)
		}
	}
}
