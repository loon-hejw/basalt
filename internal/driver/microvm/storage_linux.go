// Package microvm owns VM lifecycle and remote disks on a trusted Linux node.
package microvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

type Task struct {
	Checkpoint      string         `json:"memory_checkpoint,omitempty"`
	ResumeMode      string         `json:"resume_mode,omitempty"`
	Binding         bool           `json:"binding,omitempty"`
	ForkParent      string         `json:"fork_parent,omitempty"`
	Spec            *driver.Spec   `json:"workload,omitempty"`
	ImageKey        string         `json:"image_key,omitempty"`
	ClusterManaged  bool           `json:"cluster_managed,omitempty"`
	Workspace       *workspace.Ref `json:"project,omitempty"`
	Operator        int            `json:"project_operator_uid,omitempty"`
	ID              string         `json:"id"`
	Storage         string         `json:"storage"`
	Arch            string         `json:"arch"`
	GuestInit       bool           `json:"guest_init,omitempty"`
	TemplateVersion string         `json:"template_version"`
	KernelSHA       string         `json:"kernel_sha256"`
	CPUs            int            `json:"cpus"`
	Memory          int            `json:"memory_mib"`
	Disk            int            `json:"disk_gib"`
	State           string         `json:"state"`
	Host            string         `json:"host,omitempty"`
	Failure         string         `json:"failure,omitempty"`
	Created         time.Time      `json:"created"`
}

func (s *Store) load(id string) (Task, error) {
	var t Task
	if !taskid.Valid(id) {
		return t, errors.New("invalid task ID")
	}
	b, err := os.ReadFile(filepath.Join(s.task(id), "task.json"))
	if err != nil {
		return t, err
	}
	if err = json.Unmarshal(b, &t); err != nil {
		return t, err
	}
	if t.ID != id {
		return t, errors.New("invalid task manifest")
	}
	return t, nil
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func save(dir string, t Task) error {
	return safefs.WriteJSON(dir, "task.json", t)
}

func (c Config) Find(id string) (*Store, Task, error) {
	if !taskid.Valid(id) {
		return nil, Task{}, errors.New("invalid task ID")
	}
	var failures []error
	for p := range c.Profiles {
		s, err := c.Open(p)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		t, err := s.load(id)
		if err == nil && t.Storage == p {
			return s, t, nil
		}
		s.Close()
		if err != nil && !os.IsNotExist(err) {
			failures = append(failures, err)
		}
	}
	return nil, Task{}, errors.Join(append([]error{fmt.Errorf("task %s not found", id)}, failures...)...)
}

func (c Config) List() ([]Task, error) {
	out := []Task{}
	for p := range c.Profiles {
		s, err := c.Open(p)
		if err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(s.path)
		if err != nil {
			s.Close()
			return nil, err
		}
		for _, de := range entries {
			if !taskid.Valid(de.Name()) {
				continue
			}
			t, err := s.load(de.Name())
			if err != nil {
				s.Close()
				return nil, err
			}
			out = append(out, t)
		}
		s.Close()
	}
	slices.SortFunc(out, func(a, b Task) int { return a.Created.Compare(b.Created) })
	return out, nil
}

func (s *Store) claim(id string) (Task, *os.File, error) {
	return s.claimWriter(id, false)
}

func (s *Store) claimWriter(id string, starting bool, allowed ...string) (Task, *os.File, error) {
	var t Task
	f, err := os.OpenFile(filepath.Join(s.task(id), "writer.lock"), os.O_RDWR, 0)
	if err != nil {
		return t, nil, err
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return t, nil, fmt.Errorf("cannot acquire remote writer lock: %w", err)
	}
	t, err = s.load(id)
	if err == nil && t.Binding && !starting {
		err = errors.New("consumed warm member requires retirement")
	}
	if len(allowed) == 0 {
		allowed = []string{taskstate.Stopped}
	}
	if err == nil && !slices.Contains(allowed, t.State) {
		err = fmt.Errorf("task is %s on %s: %s", t.State, t.Host, t.Failure)
	}
	if err != nil {
		f.Close()
		return t, nil, err
	}
	return t, f, nil
}

// The backing FD is opened before boot so fsync can report writeback errors
// from this VM's lifetime, even if another client opens the path later.
func (s *Store) finish(t Task, disk *os.File, outcome error) error {
	if outcome == nil {
		outcome = disk.Sync()
	}
	if outcome == nil {
		backing, err := disk.Stat()
		current, pathErr := os.Stat(filepath.Join(s.task(t.ID), "root.ext4"))
		outcome = errors.Join(err, pathErr)
		if outcome == nil && !os.SameFile(backing, current) {
			outcome = errors.New("backing disk changed during execution")
		}
	}
	if outcome != nil {
		t.State, t.Failure = taskstate.Faulted, outcome.Error()
	} else if t.State == taskstate.Paused {
		t.Host, t.Failure = "", ""
	} else {
		t.State, t.Host, t.Failure = taskstate.Stopped, "", ""
	}
	return errors.Join(outcome, save(s.task(t.ID), t))
}

// ErrClaimRunning means the assigned writer completed its bind and must be stopped normally.
var ErrClaimRunning = errors.New("warm claim finished starting")

// DiscardConsumed recovers a bind interrupted before its supervisor could retire the disk.
func (c Config) DiscardConsumed(ctx context.Context, profile string, expected driver.Spec) error {
	if err := driver.ApplyPolicy(&expected); err != nil {
		return err
	}
	s, err := c.Open(profile)
	if err != nil {
		return err
	}
	defer s.Close()
	if !taskid.Valid(expected.ID) {
		return errors.New("invalid task ID")
	}
	for {
		err = s.discardConsumed(ctx, profile, expected)
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Lstat(s.task(expected.ID)); errors.Is(statErr, os.ErrNotExist) {
				return s.finishRemoval(ctx, expected.ID)
			}
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
}

func (s *Store) discardConsumed(ctx context.Context, profile string, expected driver.Spec) error {
	branch, err := branchLock(ctx, s.task(expected.ID), false)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.task(expected.ID), "writer.lock"), os.O_RDWR, 0)
	if err != nil {
		return errors.Join(err, branch.Close())
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if closeErr := errors.Join(f.Close(), branch.Close()); closeErr != nil {
			return closeErr
		}
		if errors.Is(err, unix.EWOULDBLOCK) {
			// A newly booting writer can publish Running without releasing its lock.
			t, readErr := s.load(expected.ID)
			if readErr != nil {
				return readErr
			}
			if err := consumedAssignment(t, profile, expected); err != nil {
				return err
			}
		}
		return err
	}
	t, err := s.load(expected.ID)
	if err != nil {
		return errors.Join(err, f.Close(), branch.Close())
	}
	if err = consumedAssignment(t, profile, expected); err != nil {
		return errors.Join(err, f.Close(), branch.Close())
	}
	return s.retire(ctx, expected.ID, f, branch)
}

func consumedAssignment(t Task, profile string, expected driver.Spec) error {
	if !t.ClusterManaged || t.Storage != profile || t.Spec == nil {
		return errors.New("disk does not belong to a cluster assignment")
	}
	if reflect.DeepEqual(*t.Spec, expected) {
		// The worker's first Stop may already have finished while boot cleared Binding.
		if t.Binding || t.State == taskstate.Stopped || t.State == taskstate.Faulted {
			return nil
		}
		if t.State == taskstate.Running {
			return ErrClaimRunning
		}
	}
	if t.State == taskstate.Faulted && reflect.DeepEqual(*t.Spec, expected.WarmSource()) {
		return nil
	}
	return errors.New("consumed disk assignment changed")
}

func (c Config) Remove(ctx context.Context, id string) error {
	s, _, err := c.Find(id)
	if err != nil {
		return err
	}
	defer s.Close()
	branch, err := branchLock(ctx, s.task(id), false)
	if err != nil {
		return err
	}
	_, lock, err := s.claimWriter(id, false, taskstate.Stopped, taskstate.Paused)
	if err != nil {
		return errors.Join(err, branch.Close())
	}
	if err := s.retire(ctx, id, lock, branch); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(c.VM.JailBase, ".checkpoints", id))
}

// retire drops the public name under the writer lease, then closes the lease
// before unlink so an NFS client cannot leave a silly-renamed open lock file.
func (s *Store) retire(ctx context.Context, id string, writer, branch *os.File) error {
	retired := filepath.Join(s.path, ".removed-"+id)
	err := os.Rename(s.task(id), retired)
	err = errors.Join(err, writer.Close(), branch.Close())
	if err != nil {
		return err
	}
	return s.finishRemoval(ctx, id)
}

// FinishRemoval resumes cleanup after a worker renamed the task and lost its reply.
// The active task path is never removed here.
func (c Config) FinishRemoval(ctx context.Context, profile, id string) error {
	if !taskid.Valid(id) {
		return errors.New("invalid task ID")
	}
	s, err := c.Open(profile)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := s.finishRemoval(ctx, id); err != nil {
		return err
	}
	if _, err := os.Stat(s.task(id)); errors.Is(err, os.ErrNotExist) {
		return os.RemoveAll(filepath.Join(c.VM.JailBase, ".checkpoints", id))
	}
	return nil
}

func (s *Store) finishRemoval(ctx context.Context, id string) error {
	for {
		err := os.RemoveAll(filepath.Join(s.path, ".removed-"+id))
		if err == nil {
			return s.dir.Sync()
		}
		if !errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, unix.EBUSY) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(40 * time.Millisecond):
		}
	}
}

func OperatorUID() (int, error) {
	s := os.Getenv("SUDO_UID")
	if s == "" {
		return 0, nil
	}
	uid, err := strconv.Atoi(s)
	if err != nil || uid < 0 {
		return 0, errors.New("invalid operator UID")
	}
	return uid, nil
}
