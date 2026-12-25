package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/core/userns"
	"github.com/hejw/basalt/internal/network"
	"github.com/hejw/basalt/internal/state"
	"golang.org/x/sys/unix"
)

const rootlessMarker = "BASALT_ROOTLESS_SERVICE"

func outerRoot(path string) (int, int) {
	data, err := os.ReadFile(path)
	if err != nil {
		return -1, 0
	}
	host, count := -1, 0
	for line := range strings.SplitSeq(string(data), "\n") {
		var inner, outer, n int
		if _, err := fmt.Sscan(line, &inner, &outer, &n); err == nil {
			if inner == 0 {
				host = outer
			}
			if inner == 1 {
				count = n
			}
		}
	}
	return host, count
}

func rootlessService() bool {
	if os.Getenv(rootlessMarker) != "1" || os.Geteuid() != 0 {
		return false
	}
	host, _ := outerRoot("/proc/self/uid_map")
	return host > 0
}

func rootlessIDs() serviceIDs {
	_, u := outerRoot("/proc/self/uid_map")
	_, g := outerRoot("/proc/self/gid_map")
	if u >= userns.ImageCount && g >= userns.ImageCount {
		return serviceIDs{1, 1}
	}
	return serviceIDs{}
}

func subrange(file, uid, name string) string {
	var out string
	_ = scanSubIDs(file, func(owner string) bool { return owner == uid || owner == name }, func(start, count uint64) error {
		if out == "" && start > 0 && count >= userns.ImageCount && start+count <= 1<<32 {
			out = fmt.Sprintf("1:%d:%d", start, userns.ImageCount)
		}
		return nil
	})
	return out
}

func EnterRootless(root, op string, parsed []string) error {
	if err := storage.PrivateStateRoot(root); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	env := append(os.Environ(), rootlessMarker+"=1", "BASALT_ROOT="+root)
	if os.Getenv("BASALT_CGROUP_ROOT") == "" {
		uid := strconv.Itoa(os.Getuid())
		base := "/sys/fs/cgroup/user.slice/user-" + uid + ".slice/user@" + uid + ".service"
		if info, e := os.Stat(base); e != nil || !info.IsDir() {
			return errors.New("rootless services require a delegated cgroup v2 directory in BASALT_CGROUP_ROOT or a systemd user manager")
		}
		env = append(env, "BASALT_CGROUP_ROOT="+filepath.Join(base, "basalt"))
	}
	opts := []string{"--user", "--map-root-user", "--mount", "--propagation", "private"}
	usr, err := user.Current()
	if err != nil {
		return err
	}
	u, g := subrange("/etc/subuid", usr.Uid, usr.Username), subrange("/etc/subgid", usr.Uid, usr.Username)
	_, um := exec.LookPath("newuidmap")
	_, gm := exec.LookPath("newgidmap")
	if u != "" && g != "" && um == nil && gm == nil {
		opts = append(opts, "--map-users="+u, "--map-groups="+g)
	}
	program := "unshare"
	if op == "exec" && len(parsed) > 0 {
		c, e := state.NewStore(root).Load(parsed[0])
		if e != nil {
			return e
		}
		if e = state.Refresh(c); e != nil {
			return e
		}
		if c.Status != state.StatusRunning {
			return errors.New("container is not running")
		}
		program, opts = "nsenter", []string{"--user=" + fmt.Sprintf("/proc/%d/ns/user", c.PID), "--setuid=0", "--setgid=0", "--"}
	} else {
		restricted, _ := os.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns")
		if _, podman := exec.LookPath("podman"); strings.TrimSpace(string(restricted)) == "1" && podman == nil {
			program, opts = "podman", []string{"unshare", "unshare", "--mount", "--propagation", "private"}
		}
	}
	binary, err := exec.LookPath(program)
	if err != nil {
		return err
	}
	argv := append(append([]string{binary}, opts...), append([]string{exe}, os.Args[1:]...)...)
	if op == "run" || op == "exec" {
		if self, _ := os.ReadFile("/proc/self/cgroup"); !strings.Contains(string(self), "/user@"+usr.Uid+".service/") && os.Getenv("BASALT_CGROUP_ROOT") == "" {
			sc, e := exec.LookPath("systemd-run")
			if e != nil {
				return e
			}
			binary, argv = sc, append([]string{sc, "--user", "--scope", "--quiet", "--"}, argv...)
		}
	}
	return syscall.Exec(binary, argv, env)
}

func rootlessNetwork(root string, req network.Request) (*network.Result, error) {
	ns := fmt.Sprintf("/proc/%d/ns/net", req.PID)
	if req.Mode == network.ModeNone {
		if len(req.Ports) > 0 {
			return nil, errors.New("port publishing requires bridge networking")
		}
		if msg, err := exec.Command("nsenter", "--net="+ns, "--", "ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
			return nil, fmt.Errorf("rootless loopback: %w: %s", err, msg)
		}
		return &network.Result{}, nil
	}
	if req.Mode != "" && req.Mode != network.ModeBridge {
		return nil, errors.New("unsupported rootless network")
	}
	if _, err := exec.LookPath("slirp4netns"); err != nil {
		args := []string{"--config-net", "--dns-forward", "169.254.1.1", "-u", "none", "-T", "none", "-U", "none", "--netns", ns}
		tcp := "none"
		if len(req.Ports) > 0 {
			ports := make([]string, len(req.Ports))
			for i, p := range req.Ports {
				ports[i] = fmt.Sprintf("%d:%d", p.Host, p.Container)
			}
			tcp = strings.Join(ports, ",")
		}
		if msg, err := exec.Command("pasta", append(args, "-t", tcp)...).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("rootless pasta: %w: %s", err, msg)
		}
		return &network.Result{DNS: "169.254.1.1", Ports: req.Ports}, nil
	}
	fd, err := unix.PidfdOpen(req.PID, 0)
	if err != nil {
		return nil, err
	}
	exit := os.NewFile(uintptr(fd), "container lifetime")
	defer exit.Close()
	rd, wr, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer rd.Close()
	defer wr.Close()
	socket := filepath.Join(storage.ContainerDir(root, req.ContainerID), "slirp.sock")
	_ = os.Remove(socket)
	cmd := exec.Command("slirp4netns", "--configure", "--disable-host-loopback", "--ready-fd=4", "--exit-fd=3", "--api-socket", socket, "--netns-type=path", ns, "tap0")
	cmd.ExtraFiles, cmd.SysProcAttr = []*os.File{exit, wr}, &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	wr.Close()
	go cmd.Wait()
	rd.SetReadDeadline(time.Now().Add(8 * time.Second))
	var b [1]byte
	if _, err = rd.Read(b[:]); err != nil {
		_ = cmd.Process.Kill()
		return nil, fmt.Errorf("start slirp4netns: %w", err)
	}
	for _, p := range req.Ports {
		conn, e := net.DialTimeout("unix", socket, time.Second)
		if e != nil {
			_ = cmd.Process.Kill()
			return nil, e
		}
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		e = json.NewEncoder(conn).Encode(map[string]any{"execute": "add_hostfwd", "arguments": map[string]any{"proto": "tcp", "host_addr": "127.0.0.1", "host_port": p.Host, "guest_port": p.Container}})
		if e == nil {
			e = conn.(*net.UnixConn).CloseWrite()
		}
		var reply map[string]json.RawMessage
		if e == nil {
			e = json.NewDecoder(conn).Decode(&reply)
		}
		conn.Close()
		if e != nil || reply["return"] == nil {
			_ = cmd.Process.Kill()
			if e != nil {
				return nil, e
			}
			return nil, fmt.Errorf("slirp4netns rejected port %d", p.Host)
		}
	}
	return &network.Result{DNS: "10.0.2.3", Ports: req.Ports}, nil
}
