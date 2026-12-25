// Package microvm owns VM lifecycle and remote disks on a trusted Linux node.
package microvm

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/snapshot"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

const ConfigPath = "/etc/basalt-sandbox/config.json"

type Profile struct {
	WorkspaceStorage *snapshot.Profile `json:"workspace_storage,omitempty"`
	Kind             string            `json:"kind"`
	Mount            string            `json:"mount"`
	ProtectedHosts   []string          `json:"protected_hosts"`
}

type VMPaths struct {
	JailBase, Firecracker, Jailer string
}

type Config struct {
	MemoryBackend     string             `json:"memory_backend,omitempty"`
	VM                VMPaths            `json:"-"`
	launch            func(string, string, int, ...string) error
	CacheRoot         string             `json:"cache_root,omitempty"`
	Kernel            string             `json:"kernel"`
	Template          string             `json:"template"`
	GuestWritableRoot bool               `json:"guest_writable_root,omitempty"`
	GuestConsole      string             `json:"guest_console,omitempty"`
	GuestInit         bool               `json:"guest_init,omitempty"`
	TemplateVersion   string             `json:"template_version"`
	HostTools         string             `json:"host_tools,omitempty"`
	Profiles          map[string]Profile `json:"profiles"`
	Deny              []netip.Prefix     `json:"deny_cidrs"`
}

type Store struct {
	dir  *os.File
	path string
}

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

func (s *Store) Close()                        { s.dir.Close() }
func (s *Store) task(id string) string         { return filepath.Join(s.path, id) }
func digest(path string) (string, error)       { return fileSHA256(path) }
func (c Config) KernelDigest() (string, error) { return digest(c.Kernel) }
func save(dir string, t Task) error            { return safefs.WriteJSON(dir, "task.json", t) }
func (s *Store) claim(id string) (Task, *os.File, error) {
	return s.claimWriter(id, false)
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (c Config) runTool(name string, args ...string) error {
	if b, err := process.BundledCommand(context.Background(), c.HostTools, name, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(b)))
	}
	return nil
}

func LoadConfigAt(path string, launch func(string, string, int, ...string) error) (Config, error) {
	c := Config{VM: VMPaths{JailBase: defaultJailBase, Firecracker: "/usr/local/bin/firecracker", Jailer: "/usr/local/bin/jailer"}, launch: launch}
	if err := storage.ReadJSON(path, &c); err != nil {
		return c, err
	}
	if !filepath.IsAbs(c.Kernel) || !filepath.IsAbs(c.Template) || c.TemplateVersion == "" || len(c.Profiles) == 0 {
		return c, errors.New("incomplete sandbox configuration")
	}
	if c.MemoryBackend != "" && c.MemoryBackend != "File" && c.MemoryBackend != "Uffd" {
		return c, errors.New("memory_backend must be File or Uffd")
	}
	switch c.GuestConsole {
	case "", "ttyS0", "ttyAMA0", "hvc0":
	default:
		return c, errors.New("unsupported guest_console")
	}
	c.CacheRoot = cmp.Or(c.CacheRoot, "/var/lib/basalt/dependency-caches")
	if !filepath.IsAbs(c.CacheRoot) || c.HostTools != "" && !filepath.IsAbs(c.HostTools) {
		return c, errors.New("cache_root and host_tools must be absolute")
	}
	for name, p := range c.Profiles {
		if p.WorkspaceStorage != nil {
			if err := p.WorkspaceStorage.Validate(); err != nil {
				return c, fmt.Errorf("workspace storage %s: %w", name, err)
			}
		}
		if name == "" || !filepath.IsAbs(p.Mount) || filepath.Clean(p.Mount) != p.Mount || (p.Kind != "nfs" && p.Kind != "s3") {
			return c, fmt.Errorf("invalid storage profile %q", name)
		}
		if len(p.ProtectedHosts) == 0 {
			return c, fmt.Errorf("storage profile %q requires its protected service hosts", name)
		}
	}
	return c, nil
}

func ConfiguredMount(info, id, mount, kind string) error {
	for line := range strings.SplitSeq(info, "\n") {
		mountPart, fsPart, ok := strings.Cut(line, " - ")
		mountFields, fsFields := strings.Fields(mountPart), strings.Fields(fsPart)
		if !ok || len(mountFields) < 6 || len(fsFields) < 3 || mountFields[0] != id || safefs.UnescapeMountInfo(mountFields[4]) != mount {
			continue
		}
		fsType, superOptions := fsFields[0], fsFields[2]
		opts := strings.Split(mountFields[5]+","+superOptions, ",")
		if !slices.Contains(opts, "rw") || slices.Contains(opts, "ro") {
			return errors.New("storage is read-only")
		}
		if kind == "nfs" && (fsType == "nfs4" || fsType == "nfs" && strings.Contains(superOptions, "vers=4")) {
			if slices.ContainsFunc(opts, func(v string) bool { return v == "nolock" || v == "local_lock=all" || v == "local_lock=flock" }) {
				return errors.New("NFS requires distributed flock")
			}
			return nil
		}
		if kind == "s3" && fsType == "fuse.juicefs" {
			return nil
		}
	}
	return fmt.Errorf("%s is not a mounted %s backend", mount, kind)
}

func (c Config) Open(name string) (*Store, error) {
	p, ok := c.Profiles[name]
	if !ok {
		return nil, fmt.Errorf("unknown storage profile %q", name)
	}
	f, err := os.Open(p.Mount)
	if err != nil {
		return nil, err
	}
	closeErr := func(err error) (*Store, error) { f.Close(); return nil, err }
	fdinfo, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", f.Fd()))
	if err != nil {
		return closeErr(err)
	}
	var mountID string
	for line := range strings.SplitSeq(string(fdinfo), "\n") {
		if v, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			mountID = strings.TrimSpace(v)
		}
	}
	info, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return closeErr(err)
	}
	if err = ConfiguredMount(string(info), mountID, p.Mount, p.Kind); err != nil {
		return closeErr(err)
	}
	store := &Store{f, fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), f.Fd())}
	if p.Kind == "s3" {
		cfg, err := os.Open(filepath.Join(store.path, ".config"))
		if err != nil {
			return closeErr(err)
		}
		defer cfg.Close()
		var effective struct {
			Format struct{ Storage string }
			Chunk  struct{ Writeback *bool }
		}
		if err = json.NewDecoder(io.LimitReader(cfg, 1<<20)).Decode(&effective); err != nil {
			return closeErr(fmt.Errorf("read effective JuiceFS settings: %w", err))
		}
		if (effective.Format.Storage != "s3" && effective.Format.Storage != "minio") || effective.Chunk.Writeback == nil || *effective.Chunk.Writeback {
			return closeErr(errors.New("expected S3-backed JuiceFS with client writeback disabled"))
		}
	}
	return store, nil
}

func (c Config) Create(profile string, cpus, mem, disk int) (Task, error) {
	return c.CreateWorkspace(profile, cpus, mem, disk, nil)
}
func (c Config) CreateWorkspace(profile string, cpus, mem, disk int, ref *workspace.Ref) (Task, error) {
	id, err := taskid.New()
	if err != nil {
		return Task{}, err
	}
	return c.createDisk(id, profile, cpus, mem, disk, ref, false, nil, "")
}
func (c Config) CreateAssigned(id, profile string, cpus, mem, disk int, ref *workspace.Ref) (Task, error) {
	if !taskid.Valid(id) {
		return Task{}, errors.New("invalid assigned ID")
	}
	return c.createDisk(id, profile, cpus, mem, disk, ref, true, nil, "")
}

func (c Config) Inspect(profile, id string) (*Task, error) {
	if !taskid.Valid(id) {
		return nil, errors.New("invalid task ID")
	}
	s, err := c.Open(profile)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	if _, err = os.Stat(s.task(id)); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	t, err := s.load(id)
	return &t, err
}

func (c Config) createDisk(id, profile string, cpus, mem, disk int, ref *workspace.Ref, managed bool, spec *driver.Spec, drive string) (t Task, err error) {
	if cpus < 1 || cpus > 32 || mem < 256 || mem > 131072 || disk < 1 || disk > 1024 {
		return t, errors.New("invalid VM quota (CPU 1..32, memory 256..131072 MiB, disk 1..1024 GiB)")
	}
	s, err := c.Open(profile)
	if err != nil {
		return t, err
	}
	defer s.Close()
	if info, err := os.Stat(c.Template); err != nil {
		return t, err
	} else if !info.Mode().IsRegular() || info.Size() > int64(disk)<<30 {
		return t, errors.New("template does not fit in the requested disk")
	}
	hash, err := digest(c.Kernel)
	if err != nil {
		return t, err
	}
	t = Task{
		ID: id, Spec: spec, ClusterManaged: managed, Storage: profile, Arch: runtime.GOARCH,
		TemplateVersion: c.TemplateVersion, GuestInit: c.GuestInit, KernelSHA: hash,
		CPUs: cpus, Memory: mem, Disk: disk, State: taskstate.Stopped, Created: time.Now().UTC(), Workspace: ref,
	}
	if ref != nil && !managed {
		if t.Operator, err = OperatorUID(); err != nil {
			return t, err
		}
	}
	tmp, err := os.MkdirTemp(s.path, ".creating-")
	if err != nil {
		return t, err
	}
	defer os.RemoveAll(tmp)
	dest := filepath.Join(tmp, "root.ext4")
	if err = seq(
		func() error { return c.copyDisk(c.Template, dest, 0660) },
		func() error { return os.Truncate(dest, int64(disk)<<30) },
		func() error { return c.runTool("resize2fs", "-f", dest) },
		func() error { return syncPath(dest) },
	); err != nil {
		return t, err
	}
	if drive != "" {
		t.ImageKey = filepath.Base(drive)
		if err = c.copyDisk(drive, filepath.Join(tmp, "image.ext4"), 0440); err != nil {
			return t, err
		}
	}
	if err = seq(
		func() error { return os.WriteFile(filepath.Join(tmp, "writer.lock"), nil, 0600) },
		func() error { return save(tmp, t) },
		func() error { return os.Rename(tmp, s.task(t.ID)) },
	); err != nil {
		return t, err
	}
	return t, s.dir.Sync()
}

func (s *Store) load(id string) (Task, error) {
	var t Task
	if !taskid.Valid(id) {
		return t, errors.New("invalid task ID")
	}
	if err := storage.ReadJSON(filepath.Join(s.task(id), "task.json"), &t); err != nil {
		return t, err
	}
	if t.ID != id {
		return t, errors.New("invalid task manifest")
	}
	return t, nil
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
		if t, err := s.load(id); err == nil && t.Storage == p {
			return s, t, nil
		} else {
			s.Close()
			if err != nil && !os.IsNotExist(err) {
				failures = append(failures, err)
			}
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

func (s *Store) finish(t Task, disk *os.File, outcome error) error {
	if outcome == nil {
		outcome = disk.Sync()
	}
	if outcome == nil {
		backing, e1 := disk.Stat()
		current, e2 := os.Stat(filepath.Join(s.task(t.ID), "root.ext4"))
		outcome = errors.Join(e1, e2)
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

var ErrClaimRunning = errors.New("warm claim finished starting")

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
	return pollUntil(ctx, 40*time.Millisecond, func() (bool, error) {
		err := s.discardConsumed(ctx, profile, expected)
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Lstat(s.task(expected.ID)); errors.Is(statErr, os.ErrNotExist) {
				return true, s.finishRemoval(ctx, expected.ID)
			}
		}
		if errors.Is(err, unix.EWOULDBLOCK) {
			return false, nil
		}
		return true, err
	})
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
			if t, readErr := s.load(expected.ID); readErr != nil {
				return readErr
			} else if checkErr := consumedAssignment(t, profile, expected); checkErr != nil {
				return checkErr
			}
		}
		return err
	}
	t, err := s.load(expected.ID)
	if err == nil {
		err = consumedAssignment(t, profile, expected)
	}
	if err != nil {
		return errors.Join(err, f.Close(), branch.Close())
	}
	return s.retire(ctx, expected.ID, f, branch)
}

func consumedAssignment(t Task, profile string, expected driver.Spec) error {
	if !t.ClusterManaged || t.Storage != profile || t.Spec == nil {
		return errors.New("disk does not belong to a cluster assignment")
	}
	if reflect.DeepEqual(*t.Spec, expected) {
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
	if err = s.retire(ctx, id, lock, branch); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(c.VM.JailBase, ".checkpoints", id))
}

func (s *Store) retire(ctx context.Context, id string, writer, branch *os.File) error {
	if err := errors.Join(os.Rename(s.task(id), filepath.Join(s.path, ".removed-"+id)), writer.Close(), branch.Close()); err != nil {
		return err
	}
	return s.finishRemoval(ctx, id)
}

func (c Config) FinishRemoval(ctx context.Context, profile, id string) error {
	if !taskid.Valid(id) {
		return errors.New("invalid task ID")
	}
	s, err := c.Open(profile)
	if err != nil {
		return err
	}
	defer s.Close()
	if err = s.finishRemoval(ctx, id); err != nil {
		return err
	}
	if _, err := os.Stat(s.task(id)); errors.Is(err, os.ErrNotExist) {
		return os.RemoveAll(filepath.Join(c.VM.JailBase, ".checkpoints", id))
	}
	return nil
}

func (s *Store) finishRemoval(ctx context.Context, id string) error {
	var lastErr error
	err := pollUntil(ctx, 40*time.Millisecond, func() (bool, error) {
		err := os.RemoveAll(filepath.Join(s.path, ".removed-"+id))
		if err == nil {
			return true, s.dir.Sync()
		}
		if !errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, unix.EBUSY) {
			return true, err
		}
		lastErr = err
		return false, nil
	})
	if err != nil && lastErr != nil && !errors.Is(err, lastErr) {
		return errors.Join(lastErr, err)
	}
	return err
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
