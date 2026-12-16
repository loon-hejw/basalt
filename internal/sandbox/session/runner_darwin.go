package session

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/process"
	sandboxpolicy "github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
)

//go:embed task.sb
var basePolicy string

func (m *Manager) runCommand(ctx context.Context, dir string, t Task, opts execution, req rpc.Request) (rpc.Result, error) {
	ws := opts.workspace
	if ws == "" {
		ws = filepath.Join(dir, "workspace")
	}
	workspace, err := filepath.EvalSymlinks(ws)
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
	home := filepath.Join(dir, "home")
	temp := filepath.Join(dir, "tmp")
	runtimeBin := filepath.Join(m.runtimeDir, "bin")
	venv := filepath.Join(workspace, ".venv")
	env := []string{"HOME=" + home, "TMPDIR=" + temp, "PATH=" + filepath.Join(venv, "bin") + ":" + runtimeBin,
		"PWD=" + cwd, "VIRTUAL_ENV=" + venv, "LANG=en_US.UTF-8", "PYTHONNOUSERSITE=1",
		"SHELL=" + filepath.Join(runtimeBin, "sh"), "npm_config_script_shell=" + filepath.Join(runtimeBin, "sh"),
		"PIP_DISABLE_PIP_VERSION_CHECK=1", "npm_config_update_notifier=false", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_EXEC_PATH=" + filepath.Join(m.runtimeDir, "libexec/git-core"),
		"GIT_TEMPLATE_DIR=" + filepath.Join(m.runtimeDir, "share/git-core/templates"), "SSL_CERT_FILE=/private/etc/ssl/cert.pem"}
	args, policy, err := m.sandboxPolicy(workspace, home, temp)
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
		policy += fmt.Sprintf("\n(allow %s (subpath (param %q)))", rights, name)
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
				policy += "\n(deny file-read* (subpath (param \"" + key + "\")))"
			}
		}
	}
	var caPath, proxyAddress string
	if t.Network == "public" {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return rpc.Result{}, err
		}
		proxy, ca, err := m.serveProxy(ctx, listener, t)
		if err != nil {
			return rpc.Result{}, err
		}
		defer proxy.Close()
		if len(ca) > 0 {
			d, err := os.MkdirTemp(dir, ".trust-")
			if err != nil {
				return rpc.Result{}, err
			}
			defer os.RemoveAll(d)
			caPath = filepath.Join(d, "ca.pem")
			if err := sandboxpolicy.WriteTrustBundle(caPath, ca); err != nil {
				return rpc.Result{}, err
			}
			args = append(args, "-D", "TRUST="+caPath)
			policy += "\n(allow file-read* (literal (param \"TRUST\")))"
		}
		port := listener.Addr().(*net.TCPAddr).Port
		policy += fmt.Sprintf("\n(allow network-outbound (remote tcp \"localhost:%d\"))", port)
		proxyAddress = "http://" + listener.Addr().String()
	} else if t.Network != "none" {
		return rpc.Result{}, errors.New("unknown network policy")
	}
	argv := append([]string(nil), req.Args...)
	if len(argv) == 0 {
		return rpc.Result{}, errors.New("missing executable")
	}
	// Keep the Linux shell spelling useful for existing MCP clients.
	if argv[0] == "/bin/bash" || argv[0] == "/bin/sh" {
		argv[0] = filepath.Join(runtimeBin, filepath.Base(argv[0]))
	}
	args = append(args, "-p", policy, filepath.Join(runtimeBin, "env"), "--")
	args = append(args, argv...)
	ctx, cancel := process.WithTimeout(ctx, restrictions.Timeout(req.Timeout))
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", args...)
	cmd.Dir = cwd
	cmd.Stdin, cmd.Stdout, cmd.Stderr = opts.stdin, opts.stdout, opts.stderr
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

func (m *Manager) python() string { return filepath.Join(m.toolBin(), "python3") }

func (m *Manager) sandboxPolicy(workspace, home, temp string) ([]string, string, error) {
	// macOS /bin/sh dispatches to the system-selected POSIX shell.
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
	policy := basePolicy
	// realpath and getcwd need metadata on ancestors, not their contents or siblings.
	ancestors := map[string]bool{}
	for _, dir := range []string{m.runtimeDir, workspace} {
		for parent := filepath.Dir(dir); parent != "/"; parent = filepath.Dir(parent) {
			ancestors[parent] = true
		}
	}
	parents := make([]string, 0, len(ancestors))
	for p := range ancestors {
		parents = append(parents, p)
	}
	sort.Strings(parents)
	for i, p := range parents {
		key := fmt.Sprintf("PARENT%d", i)
		policy += "\n(allow file-read-metadata (literal (param \"" + key + "\")))"
		args = append(args, "-D", key+"="+p)
	}
	return args, policy, nil
}

func (*Manager) probeImageIsolation(context.Context) error {
	return errors.New("native driver requires the macOS offline bundle")
}

func prepareQuota(string, *Workload) error { return nil }

func removeQuota(string, *Workload) error { return nil }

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
	rel, err := filepath.Rel(workspace, path)
	if err != nil || !filepath.IsLocal(rel) {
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

func prepareUpper(string, *Workload) error { return errors.New("writable OCI layers require Linux") }
