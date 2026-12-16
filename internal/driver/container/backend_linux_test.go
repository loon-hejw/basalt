package container

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/driver"
	ctr "github.com/hejw/basalt/internal/runtime"
	"github.com/hejw/basalt/internal/state"
)

func TestMain(m *testing.M) {
	if ctr.IsInitProcess(os.Args) {
		if err := ctr.InitMain(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func TestClassicJobPublishesAfterCleanupDeadline(t *testing.T) {
	if os.Getenv("BASALT_TEST_JOB_WORKSPACE") != "1" || os.Geteuid() != 0 {
		t.Skip("requires root in a disposable network namespace")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	root := t.TempDir()
	b := &Backend{Store: state.NewStore(root)}
	parent := t.TempDir()
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(parent, "work")
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	input, resume, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer resume.Close()
	ready, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	target, err := os.MkdirTemp("/", "basalt-job-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(target)
	spec := driver.Spec{Privileged: true, Network: driver.NetBridge, WorkingDir: target, TimeoutSec: 4,
		Args: []string{"/bin/sh", "-ec", "echo completed > result; printf ready; read go"}}
	var stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		code, err := b.RunJob(ctx, spec, driver.JobIO{WorkspaceDir: work, Stdin: input, Stdout: output, Stderr: &stderr})
		if err == nil && code != 0 {
			err = fmt.Errorf("exit %d", code)
		}
		done <- err
		output.Close()
	}()
	var marker [5]byte
	if _, err := io.ReadFull(ready, marker[:]); err != nil {
		t.Fatalf("job startup: %v (%v): %s", <-done, err, &stderr)
	}
	// Address allocation is complete. RemoveContainer must reacquire this
	// lock to release the address after the command exits.
	lock, err := storage.Lock(filepath.Join(root, "network", "allocations.json.lock"), false, 0755)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := resume.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("job finished before releasing the cleanup lock: %v", err)
	case <-time.After(time.Duration(spec.TimeoutSec) * time.Second):
	}
	lock.Close()
	if err := <-done; err != nil {
		t.Fatalf("job: %v: %s", err, &stderr)
	}
	result := filepath.Join(work, "result")
	if data, err := os.ReadFile(result); err != nil || string(data) != "completed\n" {
		t.Fatalf("completed workspace %q: %v", data, err)
	}
	spec.Network = driver.NetNone
	spec.Args = []string{"/bin/sh", "-c", "echo ordinary > result; exit 124"}
	if code, err := b.RunJob(ctx, spec, driver.JobIO{WorkspaceDir: work}); err != nil || code != 124 {
		t.Fatalf("command exit: %d, %v", code, err)
	}
	spec.TimeoutSec = 1
	spec.Args = []string{"/bin/sh", "-c", "echo partial > result; exec sleep 60"}
	if code, err := b.RunJob(ctx, spec, driver.JobIO{WorkspaceDir: work}); err != nil || code != 124 {
		t.Fatalf("timeout: %d, %v", code, err)
	}
	if data, err := os.ReadFile(result); err != nil || string(data) != "ordinary\n" {
		t.Fatalf("workspace after timeout %q: %v", data, err)
	}
	jobCtx, cancelJob := context.WithCancel(ctx)
	defer cancelJob()
	r, w := io.Pipe()
	go func() {
		var marker [1]byte
		if _, err := r.Read(marker[:]); err == nil {
			cancelJob()
		}
		r.Close()
	}()
	spec.TimeoutSec = 0
	spec.Args = []string{"/bin/sh", "-c", "echo partial > result; printf x; exec sleep 60"}
	code, err := b.RunJob(jobCtx, spec, driver.JobIO{WorkspaceDir: work, Stdout: w})
	w.Close()
	if code != -1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation: %d, %v", code, err)
	}

	// Damage only this fixture's allocation record after setup. Address
	// release must report its decode error even though the command exits 0.
	spec.Network = driver.NetBridge
	spec.Args = []string{"/bin/sh", "-ec", `echo discard > result; echo invalid > "$1"`, "job", filepath.Join(root, "network", "allocations.json")}
	code, err = b.RunJob(ctx, spec, driver.JobIO{WorkspaceDir: work})
	var syntax *json.SyntaxError
	if code != -1 || !errors.As(err, &syntax) {
		t.Fatalf("cleanup failure: %d, %v", code, err)
	}
	if data, err := os.ReadFile(result); err != nil || string(data) != "ordinary\n" {
		t.Fatalf("workspace after failed job %q: %v", data, err)
	}
}
