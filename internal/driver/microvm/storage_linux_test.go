package microvm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/driver"
	"golang.org/x/sys/unix"
)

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
		if got := ConfiguredMount(tc.info, tc.id, tc.mount, tc.kind) == nil; got != tc.ok {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
}

func TestWriterLockAndDurableOwnership(t *testing.T) {
	const id = "123456789abcdef012345678"
	s := Store{path: t.TempDir()}
	d := s.task(id)
	if e := os.Mkdir(d, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(d, "writer.lock"), nil, 0600); e != nil {
		t.Fatal(e)
	}
	task := Task{ID: id, State: "stopped"}
	if e := save(d, task); e != nil {
		t.Fatal(e)
	}
	_, lock, e := s.claim(id)
	if e != nil {
		t.Fatal(e)
	}
	defer lock.Close()
	if _, second, e := s.claim(id); e == nil {
		second.Close()
		t.Fatal("second writer acquired lock")
	}
	task.Binding = true
	if e = save(d, task); e != nil {
		t.Fatal(e)
	}
	lock.Close()
	if _, f, e := s.claim(id); e == nil {
		f.Close()
		t.Fatal("consumed member was available to an ordinary writer")
	}
	task.Binding = false
	task.State = "running"
	task.Host = "node-a"
	if e = save(d, task); e != nil {
		t.Fatal(e)
	}
	lock.Close()
	if _, next, e := s.claim(id); e == nil {
		next.Close()
		t.Fatal("an unclean owner's disk was acquired")
	}
}

func TestMissingMountFailsClosed(t *testing.T) {
	for _, kind := range []string{"nfs", "s3"} {
		dir := t.TempDir()
		cfg := Config{Profiles: map[string]Profile{kind: {Kind: kind, Mount: dir}}}
		if _, e := cfg.Create(kind, 1, 512, 3); e == nil {
			t.Fatalf("%s accepted a local directory as remote storage", kind)
		}
		entries, e := os.ReadDir(dir)
		if e != nil || len(entries) != 0 {
			t.Fatalf("unexpected local files: %v %v", entries, e)
		}
	}
}

func TestFlushFailureKeepsRemoteOwner(t *testing.T) {
	testFlushFailure(t, t.TempDir())
}

func TestMountedStorageFlushFailure(t *testing.T) {
	profile := os.Getenv("BASALT_TEST_STORAGE")
	if profile == "" {
		t.Skip("set BASALT_TEST_STORAGE to a mounted test profile")
	}
	cfg, err := LoadConfigAt(ConfigPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	mount, err := cfg.Open(profile)
	if err != nil {
		t.Fatal(err)
	}
	defer mount.Close()
	dir, err := os.MkdirTemp(mount.path, ".flush-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	testFlushFailure(t, dir)
}

func testFlushFailure(t *testing.T, parent string) {
	t.Helper()
	const id = "123456789abcdef012345678"
	store := Store{path: parent}
	dir := store.task(id)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	disk, err := os.Create(filepath.Join(dir, "root.ext4"))
	if err != nil {
		t.Fatal(err)
	}
	if err = disk.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "writer.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	task := Task{ID: id, Host: "node-a", State: "running"}
	if err = store.finish(task, disk, nil); err == nil {
		t.Fatal("failed sync was reported as a clean stop")
	}
	record, err := store.load(id)
	if err != nil || record.State != "faulted" || record.Host != "node-a" || record.Failure == "" {
		t.Fatalf("lost failed ownership: %+v, %v", record, err)
	}
	if _, lock, err := store.claim(id); err == nil {
		lock.Close()
		t.Fatal("a failed disk allowed another writer")
	}
}

func TestConsumedRemovalWaitsForWriterOnNFS(t *testing.T) {
	mount := os.Getenv("BASALT_TEST_FORK_NFS")
	if mount == "" {
		t.Skip("requires a scratch NFS mount")
	}
	cfg := Config{Profiles: map[string]Profile{"nfs": {Kind: "nfs", Mount: mount}}}
	s, err := cfg.Open("nfs")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	key, err := id.New()
	if err != nil {
		t.Fatal(err)
	}
	dir := s.task(key)
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	spec := driver.Spec{ID: key, Driver: driver.MicroVM, Tenant: "owner"}
	if err = save(dir, Task{ID: key, Storage: "nfs", Spec: &spec, ClusterManaged: true, Binding: true, State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	writer, err := os.Create(filepath.Join(dir, "writer.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := unix.Flock(int(writer.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	deadline, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if err := cfg.DiscardConsumed(deadline, "nfs", spec); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("discard waiting for writer: %v", err)
	}
	wait, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelWait()
	// A restarted worker missed the control socket during boot. The writer keeps its flock.
	running := Task{ID: key, Storage: "nfs", Spec: &spec, ClusterManaged: true, State: "running"}
	if err := save(dir, running); err != nil {
		t.Fatal(err)
	}
	if err := cfg.DiscardConsumed(wait, "nfs", spec); !errors.Is(err, ErrClaimRunning) {
		t.Fatalf("running writer did not return to normal stop: %v", err)
	}
	other := spec
	other.Owner = "different"
	if err := cfg.DiscardConsumed(wait, "nfs", other); err == nil || errors.Is(err, ErrClaimRunning) {
		t.Fatalf("changed assignment signaled stop: %v", err)
	}
	running.Binding = true
	if err := save(dir, running); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cfg.DiscardConsumed(wait, "nfs", spec) }()
	branch, err := branchLock(wait, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.retire(wait, key, writer, branch); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if err = cfg.DiscardConsumed(wait, "nfs", spec); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.path, ".removed-"+key)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired directory still present: %v", err)
	}
}

func TestRemoveWaitsForBranchOnNFS(t *testing.T) {
	mount := os.Getenv("BASALT_TEST_FORK_NFS")
	if mount == "" {
		t.Skip("requires a scratch NFS mount")
	}
	cfg := Config{Profiles: map[string]Profile{"nfs": {Kind: "nfs", Mount: mount}}}
	s, err := cfg.Open("nfs")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	key, err := id.New()
	if err != nil {
		t.Fatal(err)
	}
	dir := s.task(key)
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if err = os.WriteFile(filepath.Join(dir, "writer.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = save(dir, Task{ID: key, Storage: "nfs", State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	guard, err := branchLock(t.Context(), dir, false)
	if err != nil {
		t.Fatal(err)
	}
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
	if err = guard.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("remove did not finish after branch release")
	}
	for _, p := range []string{dir, filepath.Join(s.path, ".removed-"+key)} {
		if _, err = os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("leftover %s: %v", p, err)
		}
	}
}
