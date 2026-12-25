package session

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/rpc"
)

//go:embed task.sb
var basePolicy string

func (m *Manager) runCommand(ctx context.Context, dir string, t Task, opts execution, req rpc.Request) (rpc.Result, error) {
	workspace, err := filepath.EvalSymlinks(m.resolveWorkspace(dir, t, opts))
	if err != nil {
		return rpc.Result{}, err
	}
	wd := opts.workdir
	if wd == "" && t.Workload != nil {
		wd = t.Workload.Spec.WorkingDir
	}
	cwd, err := nativeWorkingDir(workspace, wd)
	if err != nil {
		return rpc.Result{}, err
	}
	home, temp, runtimeBin := filepath.Join(dir, "home"), filepath.Join(dir, "tmp"), m.toolBin()
	venv := filepath.Join(workspace, ".venv")
	env := []string{"HOME=" + home, "TMPDIR=" + temp, "PATH=" + filepath.Join(venv, "bin") + ":" + runtimeBin,
		"PWD=" + cwd, "VIRTUAL_ENV=" + venv, "LANG=en_US.UTF-8", "PYTHONNOUSERSITE=1",
		"SHELL=" + filepath.Join(runtimeBin, "sh"), "npm_config_script_shell=" + filepath.Join(runtimeBin, "sh"),
		"PIP_DISABLE_PIP_VERSION_CHECK=1", "npm_config_update_notifier=false", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_EXEC_PATH=" + filepath.Join(m.runtimeDir, "libexec/git-core"),
		"GIT_TEMPLATE_DIR=" + filepath.Join(m.runtimeDir, "share/git-core/templates"), "SSL_CERT_FILE=/private/etc/ssl/cert.pem"}
	args, pol, err := m.sandboxPolicy(workspace, home, temp)
	if err != nil {
		return rpc.Result{}, err
	}
	physicalCaches := make(map[string]string, len(opts.caches))
	for i, e := range opts.caches {
		name := fmt.Sprintf("CACHE%d", i)
		path, err := filepath.EvalSymlinks(e.Dir)
		if err != nil {
			return rpc.Result{}, err
		}
		physicalCaches[e.Tool] = path
		args = append(args, "-D", name+"="+path)
		rights := "file-read*"
		if e.Mode == "locked" {
			rights += " file-write*"
		}
		pol += fmt.Sprintf("\n(allow %s (subpath (param %q)))", rights, name)
		opts.env = append(opts.env, e.Variable()+"="+path)
	}
	restrictions := t.SecurityPolicy()
	if restrictions != nil {
		for i, logical := range restrictions.DenyRead {
			paths := []string{nativePath(logical, workspace, home, temp)}
			for _, e := range opts.caches {
				if !restrictions.PermitsRead(e.Target()) {
					paths = append(paths, physicalCaches[e.Tool])
				} else if suffix, ok := strings.CutPrefix(logical, e.Target()+"/"); ok {
					paths = append(paths, filepath.Join(physicalCaches[e.Tool], suffix))
				}
			}
			for j, physical := range paths {
				key := fmt.Sprintf("DENY%d_%d", i, j)
				args = append(args, "-D", key+"="+physical)
				pol += "\n(deny file-read* (subpath (param \"" + key + "\")))"
			}
		}
	}
	var caPath, proxyAddress string
	if t.Network == "public" {
		_, lAddr, ca, cleanup, err := m.openProxy(ctx, "tcp4", "127.0.0.1:0", dir, t)
		if err != nil {
			return rpc.Result{}, err
		}
		defer cleanup()
		if caPath = ca; caPath != "" {
			args = append(args, "-D", "TRUST="+caPath)
			pol += "\n(allow file-read* (literal (param \"TRUST\")))"
		}
		_, port, _ := net.SplitHostPort(lAddr)
		pol += fmt.Sprintf("\n(allow network-outbound (remote tcp \"localhost:%s\"))", port)
		proxyAddress = "http://" + lAddr
	} else if t.Network != "none" {
		return rpc.Result{}, errors.New("unknown network policy")
	}
	argv := slices.Clone(req.Args)
	if len(argv) == 0 {
		return rpc.Result{}, errors.New("missing executable")
	}
	if argv[0] == "/bin/bash" || argv[0] == "/bin/sh" {
		argv[0] = filepath.Join(runtimeBin, filepath.Base(argv[0]))
	}
	args = append(append(args, "-p", pol, filepath.Join(runtimeBin, "env"), "--"), argv...)
	ctx, cancel := process.WithTimeout(ctx, restrictions.Timeout(req.Timeout))
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", args...)
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = cwd, opts.stdin, opts.stdout, opts.stderr
	if t.Workload != nil {
		env = append(env, t.Workload.Spec.Env...)
	}
	env = append(env, opts.env...)
	if err := restrictions.CheckEnv(env); err != nil {
		return rpc.Result{}, err
	}
	cmd.Env = netutil.ProxyEnv(restrictions.TrustEnv(env, caPath), proxyAddress)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	result, err := process.RunGroup(ctx, cmd, restrictions.OutputLimit())
	return rpc.ProcessResult(result), err
}

func (m *Manager) toolBin() string { return filepath.Join(m.runtimeDir, "bin") }
func (m *Manager) python() string  { return filepath.Join(m.toolBin(), "python3") }

func (m *Manager) sandboxPolicy(workspace, home, temp string) ([]string, string, error) {
	posixShell, err := os.Readlink("/private/var/select/sh")
	if errors.Is(err, os.ErrNotExist) {
		posixShell = "/bin/bash"
	} else if err != nil {
		return nil, "", err
	}
	switch posixShell {
	case "/bin/bash", "/bin/dash", "/bin/zsh":
	default:
		return nil, "", fmt.Errorf("unknown macOS /bin/sh interpreter %q", posixShell)
	}
	args := []string{"-D", "RUNTIME=" + m.runtimeDir, "-D", "WORKSPACE=" + workspace, "-D", "TASKHOME=" + home, "-D", "TASKTMP=" + temp, "-D", "POSIXSH=" + posixShell}
	pol := basePolicy
	ancestors := map[string]struct{}{}
	for _, dir := range []string{m.runtimeDir, workspace} {
		for parent := filepath.Dir(dir); parent != "/"; parent = filepath.Dir(parent) {
			ancestors[parent] = struct{}{}
		}
	}
	for i, p := range slices.Sorted(maps.Keys(ancestors)) {
		key := fmt.Sprintf("PARENT%d", i)
		pol += "\n(allow file-read-metadata (literal (param \"" + key + "\")))"
		args = append(args, "-D", key+"="+p)
	}
	return args, pol, nil
}

func nativePath(path, workspace, home, temp string) string {
	for _, m := range [][2]string{{"/workspace", workspace}, {"/home/sandbox", home}, {"/tmp", temp}} {
		if path == m[0] || strings.HasPrefix(path, m[0]+"/") {
			return filepath.Join(m[1], strings.TrimPrefix(path, m[0]))
		}
	}
	return path
}

func nativeWorkingDir(workspace, workdir string) (string, error) {
	if workdir == "" || workdir == rpc.Workspace {
		return workspace, nil
	}
	if !strings.HasPrefix(workdir, rpc.Workspace+"/") || filepath.Clean(workdir) != workdir {
		return "", errors.New("native working directory must be within /workspace")
	}
	path, err := filepath.EvalSymlinks(filepath.Join(workspace, strings.TrimPrefix(workdir, rpc.Workspace+"/")))
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(workspace, path); err != nil || !filepath.IsLocal(rel) {
		return "", errors.New("working directory leaves workspace")
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", errors.New("working directory is not a directory")
	}
	return path, nil
}

func (*Manager) probeImageIsolation(context.Context) error {
	return errors.New("native driver requires the macOS offline bundle")
}
func prepareQuota(string, *Workload) error                                           { return nil }
func removeQuota(string, *Workload) error                                            { return nil }
func prepareUpper(string, *Workload) error                                           { return errors.New("writable OCI layers require Linux") }
func (m *Manager) platformIsolation(context.Context) (string, error)                 { return "seatbelt", nil }
func (m *Manager) chooseIsolation(_ context.Context, w *Workload) error              { w.Isolation = "seatbelt"; return nil }
func (m *Manager) processes(context.Context, Task, rpc.Request) (rpc.Result, error)  { return rpc.Result{}, rpc.ErrUnknownTool }
func (m *Manager) stopProcesses(context.Context, string) error                       { return nil }
func (m *Manager) checkIdleProcesses(context.Context, Task) error                    { return nil }
func (m *Manager) DialProcessPort(context.Context, string, int) (net.Conn, error)    { return nil, rpc.ErrUnknownTool }
func (m *Manager) residentExec(context.Context, Task, rpc.Request) (rpc.Result, bool, error) { return rpc.Result{}, false, nil }
func (m *Manager) quiesceProcesses(context.Context, string) error                    { return nil }
