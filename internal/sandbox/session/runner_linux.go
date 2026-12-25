package session

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/cgroups"
	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/core/userns"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container/isolation"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
)

func (m *Manager) toolBin() string { return filepath.Join(m.runtimeDir, "rootfs", "usr", "bin") }
func (m *Manager) python() string  { return "/usr/bin/python3" }

func (m *Manager) platformIsolation(ctx context.Context) (string, error) {
	err := m.probeImageIsolation(ctx)
	if err == nil {
		return "userns", nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if !m.HasBundle() || os.Geteuid() == 0 || isolation.LandlockABI() < 3 {
		return "", fmt.Errorf("userns isolation unavailable, no offline Landlock backend: %w", err)
	}
	return "landlock", nil
}

func (m *Manager) chooseIsolation(ctx context.Context, w *Workload) error {
	w.Isolation = "userns"
	p := w.Spec.Policy
	if p == nil {
		return nil
	}
	mode := m.isolation
	if mode == "" {
		var err error
		if mode, err = m.platformIsolation(ctx); err != nil {
			return err
		}
	}
	if mode == "landlock" {
		if !p.AllowLandlock {
			return errors.New("user namespace unavailable; this policy requires full isolation")
		}
		if w.Spec.Image != "" || w.Spec.Network == driver.NetEgress || !m.HasBundle() || len(w.Spec.CacheMounts) > 0 {
			return errors.New("Landlock process mode requires an offline bundle without OCI, credentials or cache mounts")
		}
	}
	w.Isolation = mode
	return nil
}

func (m *Manager) runCommand(ctx context.Context, dir string, t Task, opts execution, req rpc.Request) (rpc.Result, error) {
	ws := m.resolveWorkspace(dir, t, opts)
	c := isolation.Config{
		CacheMounts: opts.caches, BundleRoot: filepath.Join(m.runtimeDir, "rootfs"),
		Workspace: ws, Home: filepath.Join(dir, "home"), Temp: filepath.Join(dir, "tmp"),
		WorkingDir: "/workspace", Args: req.Args,
		Env: []string{"PATH=/workspace/.venv/bin:/usr/local/bin:/usr/bin:/bin", "HOME=/home/sandbox", "TMPDIR=/tmp", "VIRTUAL_ENV=/workspace/.venv", "SHELL=/bin/bash", "LANG=C.UTF-8", "PYTHONNOUSERSITE=1", "PIP_DISABLE_PIP_VERSION_CHECK=1", "npm_config_update_notifier=false", "GIT_TERMINAL_PROMPT=0"},
	}
	if w := t.Workload; w != nil {
		if w.ImageRoot != "" {
			c.ImageRoot, c.ImageLayers, c.WorkingDir = w.ImageRoot, w.ImageLayers, cmp.Or(w.ImageDir, "/")
			if w.Spec.WritableRoot {
				c.WritableLayer = dir
			}
			c.Env = process.AppendImageEnv([]string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/home/sandbox", "TMPDIR=/tmp"}, w.ImageEnv)
		}
		c.Env, c.WorkingDir = append(c.Env, w.Spec.Env...), cmp.Or(w.Spec.WorkingDir, c.WorkingDir)
		if len(c.Args) == 0 {
			c.Args = w.ImageArgs
		}
	}
	if opts.workdir != "" {
		c.WorkingDir = opts.workdir
		if opts.workspace != "" {
			c.WorkspaceTarget = opts.workdir
		}
	}
	c.Env = append(c.Env, opts.env...)
	for _, e := range opts.caches {
		c.Env = append(c.Env, e.Variable()+"="+e.Target())
	}
	p := t.SecurityPolicy()
	if len(opts.processFiles) > 0 {
		c.Resident, c.WorkspaceParent, c.ProcessFiles, c.ProcessPolicy = true, dir, opts.processFiles, p
		var err error
		if c.WorkspaceRelative, err = filepath.Rel(dir, ws); err != nil || !filepath.IsLocal(c.WorkspaceRelative) {
			return rpc.Result{}, errors.New("workspace must be inside its task directory")
		}
		if t.Workload != nil {
			c.ProcessCaches = slices.Clone(t.Workload.Spec.CacheMounts)
			slices.SortFunc(c.ProcessCaches, func(a, b cachemount.Mount) int { return strings.Compare(a.Tool, b.Tool) })
		}
	}
	if err := p.CheckEnv(c.Env); err != nil {
		return rpc.Result{}, err
	}
	if p != nil {
		if !opts.bootstrap {
			c.DenyRead = p.DenyRead
		}
		c.OutputLimit = p.MaxOutputBytes
	}
	switch t.Network {
	case "none":
	case "public", "egress":
		temp, err := os.MkdirTemp("", "lksb-proxy-")
		if err != nil {
			return rpc.Result{}, err
		}
		defer os.RemoveAll(temp)
		c.ProxySocket = filepath.Join(temp, "http.sock")
		_, _, caPath, cleanup, err := m.openProxy(ctx, "unix", c.ProxySocket, temp, t)
		if err != nil {
			return rpc.Result{}, err
		}
		defer cleanup()
		if c.CAFile = caPath; c.CAFile != "" {
			c.Env = p.TrustEnv(c.Env, policy.GuestCA)
		}
		c.ProxyBinary = filepath.Join(c.BundleRoot, "usr/local/bin/basalt-proxy")
		if m.runtimeDir == "" {
			exe, err := os.Executable()
			if err != nil {
				return rpc.Result{}, err
			}
			c.ProxyBinary = filepath.Join(filepath.Dir(exe), "basalt-proxy")
		}
	default:
		return rpc.Result{}, fmt.Errorf("unknown network policy %q", t.Network)
	}
	group, err := taskQuota(t.ID, t.Workload, !opts.sharedLease)
	if err != nil {
		return rpc.Result{}, err
	}
	if group != nil {
		defer group.Close()
	}
	if !c.Resident {
		var cancel context.CancelFunc
		ctx, cancel = process.WithTimeout(ctx, p.Timeout(req.Timeout))
		defer cancel()
	}
	run := isolation.Run
	if t.Workload != nil && t.Workload.Isolation == "landlock" {
		run = isolation.RunLandlock
	} else if p != nil {
		c.StackLandlock = p.AllowLandlock
	}
	out, err := run(ctx, c, group, opts.stdin, opts.stdout, opts.stderr)
	return rpc.ProcessResult(out), err
}

func (m *Manager) probeImageIsolation(ctx context.Context) error {
	dir, err := os.MkdirTemp(m.tasksDir, ".doctor-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"lower", "workspace", "home", "tmp"} {
		if err = os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			return err
		}
	}
	cfg := isolation.Config{Probe: true, ImageRoot: filepath.Join(dir, "lower"), Workspace: filepath.Join(dir, "workspace"), Home: filepath.Join(dir, "home"), Temp: filepath.Join(dir, "tmp"), WorkingDir: "/workspace"}
	res, err := isolation.Run(ctx, cfg, nil, nil, nil, nil)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("OCI isolation probe: %s", res.Stderr)
	}
	if proof, err := os.ReadFile(filepath.Join(cfg.Workspace, "isolation-proof")); err != nil {
		return err
	} else if string(proof) != "ok" {
		return errors.New("OCI probe did not update its private workspace")
	}
	return nil
}

func quotaRoot() (string, error) {
	if root := os.Getenv("BASALT_CGROUP_ROOT"); root != "" {
		if !filepath.IsAbs(root) {
			return "", errors.New("BASALT_CGROUP_ROOT must be an absolute delegated cgroup v2 directory")
		}
		return root, nil
	}
	if os.Geteuid() == 0 {
		return "/sys/fs/cgroup/basalt", nil
	}
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return filepath.Join("/sys/fs/cgroup", path, "basalt"), nil
		}
	}
	return "", errors.New("resource limits require a delegated cgroup v2 directory")
}

func (w *Workload) pidLimit() int {
	if w.PidsMax > 0 {
		return w.PidsMax
	}
	if w.Spec.Policy != nil {
		return w.Spec.Policy.PidsMax
	}
	return 0
}

func (w *Workload) hasQuota() bool {
	return w != nil && (w.Spec.CPUs > 0 || w.Spec.MemoryMiB > 0 || w.pidLimit() > 0)
}

func taskQuota(id string, w *Workload, canCreate bool) (*os.File, error) {
	if !w.hasQuota() {
		return nil, nil
	}
	root, err := quotaRoot()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root, id)
	f, err := os.Open(path)
	if !errors.Is(err, os.ErrNotExist) {
		return f, err
	}
	if !canCreate {
		return nil, errMissingQuota
	}
	group, err := cgroups.NewAt(root, id)
	if err != nil {
		return nil, fmt.Errorf("allocate delegated cgroup: %w", err)
	}
	if n := w.pidLimit(); n > 0 {
		if err = group.SetPids(n); err != nil {
			return nil, errors.Join(err, group.Delete())
		}
	}
	if w.Spec.MemoryMiB > 0 {
		if err = group.SetMemory(strconv.Itoa(w.Spec.MemoryMiB) + "m"); err != nil {
			return nil, errors.Join(err, group.Delete())
		}
	}
	if w.Spec.CPUs > 0 {
		if err = group.SetCPU(strconv.FormatFloat(w.Spec.CPUs, 'f', -1, 64)); err != nil {
			return nil, errors.Join(err, group.Delete())
		}
	}
	return os.Open(path)
}

func prepareQuota(id string, w *Workload) error {
	f, err := taskQuota(id, w, true)
	if f != nil {
		return f.Close()
	}
	return err
}

func removeQuota(id string, w *Workload) error {
	if !w.hasQuota() {
		return nil
	}
	root, err := quotaRoot()
	if err != nil {
		return err
	}
	if err = os.Remove(filepath.Join(root, id)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func prepareUpper(upper string, workload *Workload) error {
	if len(workload.ImageLayers) > 0 {
		if os.Geteuid() == 0 {
			if err := os.Chown(upper, userns.ImageBase, userns.ImageBase); err != nil {
				return err
			}
		}
		return os.Chmod(upper, 0755)
	}
	st, err := os.Stat(workload.ImageRoot)
	if err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		owner := st.Sys().(*syscall.Stat_t)
		if err = os.Chown(upper, int(owner.Uid), int(owner.Gid)); err != nil {
			return err
		}
	}
	return os.Chmod(upper, st.Mode().Perm())
}
