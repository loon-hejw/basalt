package runtime

import (
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/hejw/basalt/internal/cgroups"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/network"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/state"
	"golang.org/x/sys/unix"
)

func TestBuildInitCommandNamespacesAndCaps(t *testing.T) {
	const base = syscall.CLONE_NEWUTS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS | syscall.CLONE_NEWIPC
	cmd := buildInitCommand(ContainerSpec{Args: []string{"/bin/true"}}, "", nil)
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Cloneflags&(base|syscall.CLONE_NEWNET) != base|syscall.CLONE_NEWNET {
		t.Fatalf("init command missing namespaces: %+v", cmd.SysProcAttr)
	}
	host := buildInitCommand(ContainerSpec{Args: []string{"/bin/true"}, NetworkMode: network.ModeHost, restricted: true}, "", nil)
	if host.SysProcAttr == nil || host.SysProcAttr.Cloneflags&base != base || host.SysProcAttr.Cloneflags&syscall.CLONE_NEWNET != 0 || slices.Contains(host.Env, envHostUserNS+"=1") {
		t.Fatalf("unexpected host net config: %+v %v", host.SysProcAttr, host.Env)
	}
	capCmd := buildInitCommand(ContainerSpec{Args: []string{"/bin/true"}, NetworkMode: network.ModeHost, restricted: true, hostUserNS: true, Capabilities: []string{"CAP_NET_ADMIN", "CAP_NET_RAW"}}, "", nil)
	if !slices.Contains(capCmd.Env, envHostUserNS+"=1") || !slices.Contains(capCmd.Env, envCapabilities+`=["CAP_NET_ADMIN","CAP_NET_RAW"]`) {
		t.Fatalf("missing capability/userns env in %v", capCmd.Env)
	}
}

func TestRunAtRejectsInvalidHostNetAndCapabilityCombinations(t *testing.T) {
	st := state.NewStore(t.TempDir())
	pol := &policy.Policy{Version: 1, Network: "none"}
	ports := []network.PortMapping{{Host: 8080, Container: 80}}
	for _, tc := range []struct {
		name string
		spec ContainerSpec
	}{
		{"host_net_with_ports", ContainerSpec{Image: "alpine:3.20", Args: []string{"/bin/true"}, NetworkMode: network.ModeHost, Ports: ports}},
		{"privileged_with_caps", ContainerSpec{Args: []string{"/bin/true"}, Privileged: true, Capabilities: []string{"NET_ADMIN"}}},
		{"policy_with_host_net", ContainerSpec{Image: "alpine:3.20", Args: []string{"/bin/true"}, NetworkMode: network.ModeHost, Policy: pol}},
		{"policy_with_caps", ContainerSpec{Image: "alpine:3.20", Args: []string{"/bin/true"}, NetworkMode: network.ModeNone, Capabilities: []string{"NET_ADMIN"}, Policy: pol}},
		{"unsupported_cap", ContainerSpec{Image: "alpine:3.20", Args: []string{"/bin/true"}, Capabilities: []string{"SYS_ADMIN"}}},
		{"macvlan_with_ports", ContainerSpec{Image: "alpine:3.20", Args: []string{"/bin/true"}, NetworkMode: "macvlan:eth0,10.242.0.21/24", Ports: ports}},
		{"macvlan_invalid_spec", ContainerSpec{Image: "alpine:3.20", Args: []string{"/bin/true"}, NetworkMode: "macvlan:eth0,bad"}},
		{"policy_with_macvlan", ContainerSpec{Image: "alpine:3.20", Args: []string{"/bin/true"}, NetworkMode: "macvlan:eth0,10.242.0.21/24", Policy: pol}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RunAt(st, tc.spec); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestStartupChild(t *testing.T) {
	marker := os.Getenv("TEST_BASALT_STARTUP_MARKER")
	if marker == "" {
		return
	}
	if err := waitForParent(os.NewFile(syncFD, "sync")); err != nil {
		os.Exit(2)
	}
	if err := os.WriteFile(marker, []byte("released"), 0600); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}

func TestStartupRollsBackBeforeRelease(t *testing.T) {
	for _, stage := range []string{"network", "partial network", "network cleanup", "initial save", "release", "exit save", "success"} {
		t.Run(stage, func(t *testing.T) {
			st := state.NewStore(t.TempDir())
			marker := filepath.Join(t.TempDir(), "ran")
			failure, cleanupFailure := errors.New(stage), errors.New("cannot remove port mapping")
			partial := network.Result{IP: "172.18.0.2", HostVeth: "lkh12345678", Ports: []network.PortMapping{{Host: 8080, Container: 80}}}
			var child *exec.Cmd
			var order []string
			ops := startupOps{
				command: func(_ ContainerSpec, _ string, pipe *os.File) *exec.Cmd {
					child = exec.Command(os.Args[0], "-test.run=^TestStartupChild$")
					child.Env = append(os.Environ(), "TEST_BASALT_STARTUP_MARKER="+marker)
					child.ExtraFiles = []*os.File{pipe}
					return child
				},
				network: func(_ string, _ network.Request) (*network.Result, error) {
					order = append(order, "network")
					switch stage {
					case "network":
						return nil, failure
					case "partial network", "network cleanup":
						return &partial, failure
					}
					return &network.Result{}, nil
				},
				teardown: func(_, _, veth, ip string, ports []network.PortMapping) error {
					order = append(order, "teardown")
					if child.ProcessState == nil {
						t.Error("teardown started before child was reaped")
					}
					if (stage == "partial network" || stage == "network cleanup") && (veth != partial.HostVeth || ip != partial.IP || !reflect.DeepEqual(ports, partial.Ports)) {
						t.Fatalf("lost partial network during rollback: %s %s %v", veth, ip, ports)
					}
					if stage == "network cleanup" {
						return cleanupFailure
					}
					return nil
				},
				save: func(c *state.Container) error {
					label := "initial save"
					if c.Status == state.StatusExited {
						label = "exit save"
					}
					order = append(order, label)
					if label == stage {
						return failure
					}
					return st.Save(c)
				},
				release: func(w *os.File) error {
					order = append(order, "release")
					if stage == "release" {
						return failure
					}
					_, err := w.Write([]byte{syncReady})
					return err
				},
			}
			id, err := startContainer(st, ContainerSpec{Args: []string{"probe"}}, ops)
			if stage == "success" && err != nil || stage != "success" && !errors.Is(err, failure) {
				t.Fatalf("got %v", err)
			}
			_, ran := os.Stat(marker)
			if stage == "network cleanup" {
				record, loadErr := st.Load(id)
				if !errors.Is(err, cleanupFailure) || !errors.Is(ran, os.ErrNotExist) || loadErr != nil ||
					record.Status != state.StatusExited || record.IP != partial.IP || record.HostVeth != partial.HostVeth || !reflect.DeepEqual(record.Ports, partial.Ports) {
					t.Fatalf("failed rollback: %q %v %v %+v %v", id, err, ran, record, loadErr)
				}
				return
			}
			if stage == "exit save" || stage == "success" {
				if ran != nil || id == "" || !reflect.DeepEqual(order, []string{"network", "initial save", "release", "exit save"}) {
					t.Fatalf("committed run %q %v %v", id, ran, order)
				}
			} else {
				if dirs, err := os.ReadDir(filepath.Join(st.Root, "containers")); err != nil || len(dirs) != 0 || id != "" || !errors.Is(ran, os.ErrNotExist) {
					t.Fatalf("rollback: %q, %v, %v, %v", id, dirs, ran, err)
				}
				if stage != "network" && order[len(order)-1] != "teardown" {
					t.Fatalf("cleanup order %v", order)
				}
			}
		})
	}
}

func TestStartupCleansRejectedLimit(t *testing.T) {
	st, root := state.NewStore(t.TempDir()), t.TempDir()
	control := filepath.Join(root, "cgroup.subtree_control")
	must(t, os.WriteFile(control, []byte("pids"), 0644))
	if id, err := startContainer(st, ContainerSpec{Args: []string{"probe"}, CPU: "NaN"}, startupOps{group: func(id string) (*cgroups.Cgroup, error) { return cgroups.NewAt(root, id) }}); err == nil || id != "" {
		t.Fatalf("unexpected result %q %v", id, err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 || entries[0].IsDir() {
		t.Fatalf("cgroup cleanup: %v %v", entries, err)
	}
	if data, err := os.ReadFile(control); err != nil || string(data) != "pids" {
		t.Fatalf("rejected limit changed delegated controllers: %q %v", data, err)
	}
	if entries, err := os.ReadDir(filepath.Dir(storage.ContainerDir(st.Root, "example"))); err != nil || len(entries) != 0 {
		t.Fatalf("container cleanup: %v %v", entries, err)
	}
}

func TestForegroundHelperBuild(t *testing.T) {
	exe, err := os.Open("/proc/self/exe")
	must(t, err)
	defer exe.Close()
	for _, mode := range []string{"1", "", "unknown"} {
		if err := checkForegroundHelper(exe, mode); err == nil || !strings.Contains(err.Error(), "fs.suid_dumpable") {
			t.Fatalf("suid_dumpable %q: %v", mode, err)
		}
	}
	_, _, errno := syscall.AllThreadsSyscall(unix.SYS_GETPID, 0, 0, 0)
	err = checkForegroundHelper(exe, "0")
	if errno != 0 {
		if !errors.Is(err, errno) {
			t.Fatalf("expected thread-state preflight failure %v, got %v", errno, err)
		}
		return
	}
	must(t, err)
	if loader, err := os.Open("/bin/sh"); err == nil {
		defer loader.Close()
		binary, err := elf.NewFile(loader)
		if err != nil {
			t.Skip("system shell is not ELF")
		}
		for _, p := range binary.Progs {
			if p.Type == elf.PT_INTERP && checkForegroundHelper(loader, "2") == nil {
				t.Fatal("accepted dynamic helper")
			}
		}
	}
}

func TestForegroundHelperEntry(t *testing.T) {
	const probe = "BASALT_TEST_EXEC_DUMP_MODE"
	if want := os.Getenv(probe); want != "" {
		if mode, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err != nil || strconv.Itoa(mode) != want {
			t.Fatalf("initial dump mode %d, want %s: %v", mode, want, err)
		}
		if cwd, err := os.Getwd(); err != nil || cwd != "/" {
			t.Fatalf("initial cwd %q: %v", cwd, err)
		}
		if flags, err := unix.FcntlInt(3, unix.F_GETFL, 0); err != nil || flags&unix.O_PATH == 0 {
			t.Fatalf("executable fd flags %#x: %v", flags, err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(execControlFD, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFIFO {
			t.Fatalf("control fd mode %#o: %v", st.Mode, err)
		}
		fds, err := os.ReadDir("/proc/self/fd")
		must(t, err)
		for _, f := range fds {
			if fd, err := strconv.Atoi(f.Name()); err == nil && unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR {
				t.Fatalf("inherited directory fd %d", fd)
			}
		}
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("requires root and Linux namespaces")
	}
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_GETPID, 0, 0, 0); errno != 0 {
		t.Skip("requires the static build")
	}
	mode, err := os.ReadFile("/proc/sys/fs/suid_dumpable")
	must(t, err)
	hostMode := strings.TrimSpace(string(mode))
	exe, err := sealedForegroundHelper()
	if hostMode != "0" && hostMode != "2" {
		if err == nil || !strings.Contains(err.Error(), "fs.suid_dumpable") {
			t.Fatalf("restricted exec under fs.suid_dumpable=%q: %v", hostMode, err)
		}
		return
	}
	must(t, err)
	defer exe.Close()
	img, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", exe.Fd()))
	must(t, err)
	defer img.Close()
	info, err := img.Stat()
	must(t, err)
	seals, err := unix.FcntlInt(img.Fd(), unix.F_GET_SEALS, 0)
	const wantSeals = unix.F_SEAL_WRITE | unix.F_SEAL_SHRINK | unix.F_SEAL_GROW | unix.F_SEAL_SEAL
	if err != nil || seals&wantSeals != wantSeals || info.Mode().Perm() != 0711 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Fatalf("helper mode %s, seals %#x: %v", info.Mode(), seals, err)
	}
	target := exec.Command("sleep", "60")
	target.Dir = "/"
	target.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  unix.CLONE_NEWUSER | unix.CLONE_NEWPID | unix.CLONE_NEWNS | unix.CLONE_NEWUTS | unix.CLONE_NEWIPC | unix.CLONE_NEWNET,
		UidMappings: serviceMap(200000), GidMappings: serviceMap(200000), Credential: &syscall.Credential{NoSetGroups: true},
	}
	if err := target.Start(); errors.Is(err, unix.EPERM) {
		t.Skipf("namespace creation unavailable: %v", err)
	} else {
		must(t, err)
	}
	defer func() { target.Process.Kill(); target.Wait() }()
	proc, err := os.Open(fmt.Sprintf("/proc/%d", target.Process.Pid))
	must(t, err)
	defer proc.Close()
	cmd := foregroundCommand(proc, exe, []string{"-test.run=^TestForegroundHelperEntry$"})
	cmd.Env = []string{probe + "=" + hostMode}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := runForegroundExec(cmd); err != nil {
		t.Fatalf("exec probe: %v\n%s", err, &output)
	}
}

func TestOpenVolumeTarget(t *testing.T) {
	root := t.TempDir()
	fd, err := openVolumeTarget(root, "/workspace/build")
	must(t, err)
	defer fd.Close()
	st, err := fd.Stat()
	must(t, err)
	if target, err := os.Stat(filepath.Join(root, "workspace/build")); err != nil || !os.SameFile(st, target) {
		t.Fatal(target, err)
	}
	must(t, os.Symlink("workspace", filepath.Join(root, "alias")))
	for _, target := range []string{"/alias", "/alias/build", "workspace", "/"} {
		if f, err := openVolumeTarget(root, target); err == nil {
			f.Close()
			t.Errorf("unexpected destination %s", target)
		}
	}

	fd2, err := safefs.OpenMountTarget(root, "/etc/keepalived/keepalived.conf", false)
	must(t, err)
	defer fd2.Close()
	if st, err := os.Lstat(filepath.Join(root, "etc/keepalived/keepalived.conf")); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("expected regular file mount target, got st=%v err=%v", st, err)
	}
	must(t, os.Symlink("keepalived.conf", filepath.Join(root, "etc/keepalived/link.conf")))
	for _, bad := range []string{"/etc/keepalived/link.conf", "/etc/keepalived"} {
		if f, err := safefs.OpenMountTarget(root, bad, false); err == nil {
			f.Close()
			t.Fatalf("accepted invalid regular-file mount target %s", bad)
		}
	}
}
