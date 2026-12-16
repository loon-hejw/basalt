//go:build darwin || linux

package session

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/filetree"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/diskquota"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/snapshot"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

type Manager struct {
	isolation                     string
	runtimeDir, tasksDir, version string
	profiles                      map[string]snapshot.Profile
	stores                        map[string]snapshot.Backend
}

// Workload holds the immutable image root and the session's creation options.
type Workload struct {
	PidsMax     int         `json:"pids_max,omitempty"`
	Isolation   string      `json:"isolation_mode,omitempty"`
	ImageLease  *os.File    `json:"-"`
	Spec        driver.Spec `json:"spec"`
	ImageRoot   string      `json:"image_root,omitempty"`
	ImageLayers []string    `json:"image_layers,omitempty"`
	ImageEnv    []string    `json:"image_env,omitempty"`
	ImageDir    string      `json:"image_dir,omitempty"`
	ImageArgs   []string    `json:"image_args,omitempty"`
}

// A missing kernel cgroup must be restored under the exclusive task lease.
var errMissingQuota = errors.New("task cgroup needs initialization")

type execution struct {
	processFiles   []*os.File
	caches         []cachemount.Lease
	record         bool
	bootstrap      bool
	sharedLease    bool
	workspace      string
	workdir        string
	stdin          io.Reader
	env            []string
	stdout, stderr io.Writer
}

type Task struct {
	ForkParent string         `json:"fork_parent,omitempty"`
	Workload   *Workload      `json:"workload,omitempty"`
	Workspace  *workspace.Ref `json:"project,omitempty"`
	ID         string         `json:"id"`
	State      string         `json:"state"`
	Storage    string         `json:"storage"`
	Network    string         `json:"network"`
	Runtime    string         `json:"runtime"`
}

func Open(bundle string) (*Manager, error) {
	return OpenAt(bundle, filepath.Join(bundle, "data", "tasks"))
}

// OpenAt accepts an empty bundle for OCI-only Linux installations.
func OpenAt(bundle, tasks string) (*Manager, error) {
	var err error
	if bundle != "" {
		bundle, err = filepath.EvalSymlinks(bundle)
	}
	if err != nil {
		return nil, err
	}
	m := &Manager{stores: map[string]snapshot.Backend{}, runtimeDir: filepath.Join(bundle, "runtime"), tasksDir: tasks}
	if bundle != "" {
		b, err := os.ReadFile(filepath.Join(m.runtimeDir, "sources.lock"))
		if err != nil {
			return nil, fmt.Errorf("open the complete %s release (missing runtime/sources.lock): %w", runtime.GOOS, err)
		}
		m.version = fmt.Sprintf("%s-%s-v1-%x", runtime.GOOS, runtime.GOARCH, sha256.Sum256(b))
		cfg, err := os.ReadFile(filepath.Join(bundle, "config.json"))
		if err == nil {
			var c struct {
				Storage map[string]snapshot.Profile `json:"storage"`
			}
			if err = json.Unmarshal(cfg, &c); err != nil {
				return nil, err
			}
			m.profiles = c.Storage
			for name, p := range m.profiles {
				if name == "" || name == "local" {
					return nil, fmt.Errorf("reserved storage profile %q", name)
				}
				if m.stores[name], err = p.Open(context.Background()); err != nil {
					return nil, fmt.Errorf("profile %s: %w", name, err)
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	} else {
		m.runtimeDir = ""
		m.version = runtime.GOOS + "-" + runtime.GOARCH + "-oci-v1"
	}
	if err = os.MkdirAll(m.tasksDir, 0700); err != nil {
		return nil, err
	}
	local, err := (snapshot.Profile{Directory: filepath.Dir(m.tasksDir)}).Open(context.Background())
	if err != nil {
		return nil, err
	}
	m.stores["local"] = local
	return m, nil
}

func (m *Manager) path(id string) string { return filepath.Join(m.tasksDir, id) }

// Existing sessions keep their original directory layout. New disk-limited
// sessions put mutable files below a project-inheriting directory.
func (m *Manager) dataPath(id string) string {
	dir := m.path(id)
	data := filepath.Join(dir, "data")
	if info, err := os.Lstat(data); err == nil && info.IsDir() {
		dir = data
	}
	private := filepath.Join(dir, "private")
	if info, err := os.Lstat(private); err == nil && info.IsDir() {
		return private
	}
	return dir
}

func (m *Manager) SupportsDiskQuota() bool { return diskquota.Supported(m.tasksDir) }

func createData(dir string, w *Workload) (string, error) {
	if w == nil {
		return dir, nil
	}
	if w.Spec.Driver == driver.Container && w.Spec.RequiresDiskQuota() {
		dir = filepath.Join(dir, "data")
		if err := os.Mkdir(dir, 0700); err != nil {
			return "", err
		}
		if err := diskquota.Assign(dir, w.Spec.DiskGiB); err != nil {
			return "", errors.Join(err, os.Remove(dir))
		}
	}
	if w.Spec.WritableRoot {
		dir = filepath.Join(dir, "private")
		if err := os.Mkdir(dir, 0700); err != nil {
			return "", err
		}
	}
	return dir, nil
}

func removeTaskDirectory(dir string) error {
	return diskquota.Remove(filepath.Join(dir, "data"), func() error { return filetree.RemoveTree(dir) })
}

func save(dir string, t Task) error {
	return safefs.WriteJSON(dir, "task.json", t)
}

func (m *Manager) load(id string) (Task, error) {
	var t Task
	if !taskid.Valid(id) {
		return t, errors.New("invalid task ID")
	}
	b, err := os.ReadFile(filepath.Join(m.path(id), "task.json"))
	if err != nil {
		return t, err
	}
	if err = json.Unmarshal(b, &t); err != nil {
		return t, err
	}
	if t.ID != id || t.Runtime != m.version {
		return t, errors.New("task metadata or runtime version mismatch")
	}
	return t, nil
}

func (m *Manager) Running(id string) (Task, error) {
	t, err := m.load(id)
	if err == nil && t.Workload != nil {
		err = t.Workload.Spec.CheckPolicy()
	}
	if err == nil && t.State != taskstate.Running {
		err = fmt.Errorf("task %s is %s", id, t.State)
	}
	return t, err
}

// Shared leases cover a complete tool call. Lifecycle and snapshot operations drain them first.
func (m *Manager) lock(ctx context.Context, id string, mode int) (*os.File, error) {
	return m.lockFile(ctx, id, "lock", mode, os.O_RDWR)
}

func (m *Manager) lockFile(ctx context.Context, id, name string, mode, flags int) (*os.File, error) {
	if !taskid.Valid(id) {
		return nil, errors.New("invalid task ID")
	}
	f, err := os.OpenFile(filepath.Join(m.path(id), name), flags, 0600)
	if err != nil {
		return nil, err
	}
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	for {
		err = unix.Flock(int(f.Fd()), mode|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}

func (m *Manager) List() ([]Task, error) {
	list := []Task{}
	entries, err := os.ReadDir(m.tasksDir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || !taskid.Valid(e.Name()) {
			continue
		}
		t, err := m.load(e.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		list = append(list, t)
	}
	return list, nil
}

func (m *Manager) profile(name string) (snapshot.Backend, error) {
	p, ok := m.stores[name]
	if !ok {
		return p, fmt.Errorf("unknown storage profile %q", name)
	}
	return p, nil
}

func (m *Manager) Doctor(ctx context.Context) error {
	if !m.HasBundle() {
		mode, err := m.platformIsolation(ctx)
		if err != nil {
			return err
		}
		m.isolation = mode
		return m.probeImageIsolation(ctx)
	}
	for _, name := range []string{"env", "ls", "cat", "sh", "bash", "python3", "node", "npm", "git", "curl"} {
		st, err := os.Stat(filepath.Join(m.toolBin(), name))
		if err != nil {
			return fmt.Errorf("incomplete runtime: %w", err)
		}
		if !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
			return fmt.Errorf("runtime tool %s is not executable", name)
		}
	}
	var err error
	m.isolation, err = m.platformIsolation(ctx)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(m.tasksDir, ".doctor-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"home", "workspace", "tmp"} {
		if err = os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			return err
		}
	}
	marker := filepath.Join(dir, "private-marker")
	if err = os.WriteFile(marker, []byte("manager only"), 0600); err != nil {
		return err
	}
	res, err := m.run(ctx, dir, Task{Workload: &Workload{Isolation: m.isolation}, Network: "none"}, execution{}, rpc.Request{Args: []string{"sh", "-c", `printf ok > proof && cat proof && ! cat "$1" 2>/dev/null`, "doctor", marker}, Timeout: 10})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 || res.Stdout != "ok" {
		return fmt.Errorf("task isolation check failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (m *Manager) TaskFile(id string) string { return filepath.Join(m.path(id), "task.json") }

func (m *Manager) Inspect(id string) (Task, error) { return m.load(id) }

func (m *Manager) RuntimeVersion() string { return m.version }

func (m *Manager) HasBundle() bool { return m.runtimeDir != "" }

func (m *Manager) Profiles() []string {
	profiles := []string{"local"}
	for p := range m.profiles {
		profiles = append(profiles, p)
	}
	slices.Sort(profiles)
	return profiles
}
