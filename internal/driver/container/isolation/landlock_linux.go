package isolation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/policy"
	"golang.org/x/sys/unix"
)

const (
	LandlockCommand = "__sandbox_landlock"
	readRights      = unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR | unix.LANDLOCK_ACCESS_FS_EXECUTE
	fileWrite       = unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE
	dirWrite        = fileWrite | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE | unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_MAKE_REG | unix.LANDLOCK_ACCESS_FS_MAKE_SYM | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO | unix.LANDLOCK_ACCESS_FS_REFER
)

func LandlockABI() int {
	if v, _, err := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION); err == 0 {
		return int(v)
	}
	return 0
}

type grant struct {
	path  string
	write bool
}

func restrictFiles(grants []grant, offline bool) error {
	abi := LandlockABI()
	if abi < 3 {
		return errors.New("Landlock process isolation requires filesystem ABI 3 or later")
	}
	attr := unix.LandlockRulesetAttr{Access_fs: readRights | dirWrite | unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK | unix.LANDLOCK_ACCESS_FS_MAKE_SOCK}
	size := uintptr(8)
	if offline {
		if abi >= 9 {
			attr.Access_fs |= 1 << 16
		}
		if abi >= 4 {
			attr.Access_net, size = unix.LANDLOCK_ACCESS_NET_BIND_TCP|unix.LANDLOCK_ACCESS_NET_CONNECT_TCP, 16
		}
		if abi >= 6 {
			attr.Scoped, size = unix.LANDLOCK_SCOPE_SIGNAL|unix.LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET, 24
		}
	}
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), size, 0)
	if errno != 0 {
		return errno
	}
	defer unix.Close(int(fd))
	for _, g := range grants {
		f, err := unix.Open(g.path, unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("Landlock grant %s: %w", g.path, err)
		}
		rights := uint64(readRights)
		if g.write {
			rights |= dirWrite
			if !offline || abi >= 9 {
				rights |= unix.LANDLOCK_ACCESS_FS_MAKE_SOCK
			}
		}
		var st unix.Stat_t
		if err = unix.Fstat(f, &st); err == nil {
			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				rights &= unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_EXECUTE | fileWrite
			}
			rule := unix.LandlockPathBeneathAttr{Allowed_access: rights, Parent_fd: int32(f)}
			if _, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&rule)), 0, 0, 0); e != 0 {
				err = e
			}
		}
		unix.Close(f)
		if err != nil {
			return fmt.Errorf("Landlock grant %s: %w", g.path, err)
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	if _, _, errno = unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); errno != 0 {
		return errno
	}
	return nil
}

func RunLandlock(ctx context.Context, c Config, group *os.File, stdin io.Reader, stdout, stderr io.Writer) (process.Result, error) {
	if os.Geteuid() == 0 || c.ImageRoot != "" || c.ProxySocket != "" || len(c.CacheMounts) != 0 {
		return process.Result{}, errors.New("Landlock process mode requires an unprivileged offline bundle without mounts")
	}
	if group == nil {
		if value := os.Getenv("BASALT_LANDLOCK_UID_PIDS"); value != "" {
			n, err := strconv.ParseUint(value, 10, 32)
			if err != nil || n == 0 {
				return process.Result{}, errors.New("invalid Landlock OS-user process budget")
			}
			c.ProcessLimit = n
		}
	}
	sub, err := selfCommand(ctx, LandlockCommand, "BASALT_SANDBOX_INIT", c, group, &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL})
	if err != nil {
		return process.Result{}, err
	}
	sub.Stdin, sub.Stdout, sub.Stderr = stdin, stdout, stderr
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return process.RunGroup(ctx, sub, c.OutputLimit)
}

func mappedPath(s string, c Config) string {
	for _, p := range [][2]string{{"/workspace", c.Workspace}, {"/home/sandbox", c.Home}, {"/tmp", c.Temp}, {"/usr", filepath.Join(c.BundleRoot, "usr")}, {"/bin", filepath.Join(c.BundleRoot, "usr/bin")}} {
		if s == p[0] || strings.HasPrefix(s, p[0]+"/") {
			return filepath.Join(p[1], strings.TrimPrefix(s, p[0]))
		}
	}
	return s
}

func LandlockInit() error {
	runtime.LockOSThread()
	if os.Geteuid() == 0 {
		return errors.New("Landlock offline tasks require an unprivileged account")
	}
	var c Config
	if err := json.Unmarshal([]byte(os.Getenv("BASALT_SANDBOX_INIT")), &c); err != nil {
		return err
	}
	if len(c.Args) == 0 || c.ImageRoot != "" || c.ProxySocket != "" {
		return errors.New("invalid offline process request")
	}
	c.WorkingDir = filepath.Clean(c.WorkingDir)
	if c.WorkingDir != "/workspace" && !strings.HasPrefix(c.WorkingDir, "/workspace/") {
		return errors.New("Landlock workdir must be in /workspace")
	}
	var err error
	if c.Workspace, err = filepath.EvalSymlinks(c.Workspace); err != nil {
		return err
	}
	grants := []grant{{c.BundleRoot, false}, {c.Workspace, true}, {c.Home, true}, {c.Temp, true}}
	for _, s := range []string{"/usr/lib", "/lib64", "/bin/sh", "/bin/bash", "/usr/bin/env", "/etc/ld.so.cache", "/etc/os-release", "/etc/debian_version", "/etc/mime.types", "/dev/null", "/dev/zero", "/dev/urandom", "/dev/random"} {
		if target, err := filepath.EvalSymlinks(s); err == nil {
			grants = append(grants, grant{target, strings.HasPrefix(s, "/dev/")})
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for i := range grants {
		if grants[i].path, err = filepath.EvalSymlinks(grants[i].path); err != nil {
			return err
		}
	}
	for _, v := range c.DenyRead {
		name := mappedPath(v, c)
		for ancestor := name; ; ancestor = filepath.Dir(ancestor) {
			if real, e := filepath.EvalSymlinks(ancestor); e == nil {
				name = filepath.Join(real, strings.TrimPrefix(name, ancestor))
				break
			} else if !errors.Is(e, os.ErrNotExist) || ancestor == "/" {
				return e
			}
		}
		for _, g := range grants {
			if name == g.path || name == "/" || strings.HasPrefix(name, g.path+"/") || strings.HasPrefix(g.path, name+"/") {
				return fmt.Errorf("Landlock process mode cannot enforce deny_read %q within a required grant", v)
			}
		}
	}
	root, err := unix.Open(c.Workspace, unix.O_DIRECTORY|unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	relative := strings.TrimPrefix(strings.TrimPrefix(c.WorkingDir, "/workspace"), "/")
	if relative == "" {
		relative = "."
	}
	work, err := unix.Openat2(root, relative, &unix.OpenHow{Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS})
	if err != nil {
		return err
	}
	defer unix.Close(work)
	if err = unix.Fchdir(work); err != nil {
		return err
	}
	os.Clearenv()
	for _, v := range c.Env {
		if k, val, ok := strings.Cut(v, "="); ok {
			if err = os.Setenv(k, val); err != nil {
				return err
			}
		}
	}
	for _, k := range []string{"HOME", "TMPDIR", "VIRTUAL_ENV", "SHELL"} {
		if err = os.Setenv(k, mappedPath(os.Getenv(k), c)); err != nil {
			return err
		}
	}
	search := strings.Split(os.Getenv("PATH"), ":")
	for i := range search {
		search[i] = mappedPath(search[i], c)
	}
	arch := "aarch64"
	if runtime.GOARCH == "amd64" {
		arch = "x86_64"
	}
	if err = errors.Join(os.Setenv("PATH", strings.Join(search, ":")), os.Setenv("LD_LIBRARY_PATH", filepath.Join("/usr/lib", arch+"-linux-gnu")+":"+filepath.Join(c.BundleRoot, "usr/lib", arch+"-linux-gnu"))); err != nil {
		return err
	}
	program, err := exec.LookPath(mappedPath(c.Args[0], c))
	if err != nil {
		return err
	}
	if c.ProcessLimit > 0 {
		var limit unix.Rlimit
		if err = unix.Getrlimit(unix.RLIMIT_NPROC, &limit); err != nil {
			return err
		}
		limit.Max = min(limit.Max, c.ProcessLimit)
		limit.Cur = min(limit.Cur, limit.Max)
		if err = unix.Setrlimit(unix.RLIMIT_NPROC, &limit); err != nil {
			return err
		}
	}
	if err = restrictFiles(grants, true); err != nil {
		return err
	}
	if err = installOfflineFilter(); err != nil {
		return err
	}
	c.Args[0] = program
	return unix.Exec(program, c.Args, os.Environ())
}

func installOfflineFilter() error {
	if err := policy.RestrictSyscalls(); err != nil {
		return err
	}
	const (
		load = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		eq   = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		ret  = unix.BPF_RET | unix.BPF_K
		deny = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	)
	f := []unix.SockFilter{{Code: load, K: 0}}
	blocked := []uint32{unix.SYS_PTRACE, unix.SYS_PROCESS_VM_READV, unix.SYS_PROCESS_VM_WRITEV, unix.SYS_PIDFD_OPEN, unix.SYS_PIDFD_GETFD, unix.SYS_PIDFD_SEND_SIGNAL, unix.SYS_PROCESS_MADVISE, unix.SYS_PROCESS_MRELEASE,
		unix.SYS_SETPGID, unix.SYS_SETSID, unix.SYS_UNSHARE, unix.SYS_SETNS, unix.SYS_MOUNT, unix.SYS_OPEN_BY_HANDLE_AT, unix.SYS_FANOTIFY_INIT, unix.SYS_PERF_EVENT_OPEN, unix.SYS_BPF, unix.SYS_USERFAULTFD,
		unix.SYS_KEYCTL, unix.SYS_ADD_KEY, unix.SYS_REQUEST_KEY, unix.SYS_MSGGET, unix.SYS_MSGSND, unix.SYS_MSGRCV, unix.SYS_MSGCTL, unix.SYS_SHMGET, unix.SYS_SHMAT, unix.SYS_SHMCTL, unix.SYS_SEMGET, unix.SYS_SEMCTL, unix.SYS_SEMTIMEDOP, unix.SYS_SEMOP,
		unix.SYS_MQ_OPEN, unix.SYS_MQ_UNLINK, unix.SYS_MQ_TIMEDSEND, unix.SYS_MQ_TIMEDRECEIVE, unix.SYS_MQ_NOTIFY, unix.SYS_MQ_GETSETATTR,
		unix.SYS_SCHED_SETSCHEDULER, unix.SYS_SCHED_SETPARAM, unix.SYS_SCHED_SETATTR, unix.SYS_SCHED_SETAFFINITY, unix.SYS_SETPRIORITY, unix.SYS_IOPRIO_SET}
	if LandlockABI() >= 9 {
		f = append(f, unix.SockFilter{Code: eq, K: unix.SYS_SOCKET, Jf: 3}, unix.SockFilter{Code: load, K: 16}, unix.SockFilter{Code: eq, K: unix.AF_UNIX, Jt: 1}, unix.SockFilter{Code: ret, K: deny}, unix.SockFilter{Code: load, K: 0})
	} else {
		blocked = append(blocked, unix.SYS_SOCKET, unix.SYS_CONNECT, unix.SYS_BIND, unix.SYS_SENDMSG, unix.SYS_SENDMMSG, unix.SYS_SENDTO)
	}
	if LandlockABI() < 6 {
		pid := uint32(unix.Getpid())
		for _, nr := range []uint32{unix.SYS_KILL, unix.SYS_TKILL, unix.SYS_TGKILL, unix.SYS_RT_SIGQUEUEINFO, unix.SYS_RT_TGSIGQUEUEINFO} {
			check := []unix.SockFilter{{Code: load, K: 16}}
			if nr == unix.SYS_KILL && unix.Getpgrp() == int(pid) {
				check = append(check, unix.SockFilter{Code: eq, K: 0, Jf: 1}, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW})
			}
			check = append(check, unix.SockFilter{Code: eq, K: pid, Jf: 1}, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW}, unix.SockFilter{Code: ret, K: deny})
			f = append(f, append([]unix.SockFilter{{Code: eq, K: nr, Jf: uint8(len(check))}}, check...)...)
		}
	}
	for _, n := range blocked {
		f = append(f, unix.SockFilter{Code: eq, K: n, Jf: 1}, unix.SockFilter{Code: ret, K: deny})
	}
	f = append(f, unix.SockFilter{Code: eq, K: unix.SYS_PRLIMIT64, Jf: 3}, unix.SockFilter{Code: load, K: 16}, unix.SockFilter{Code: eq, K: 0, Jt: 1}, unix.SockFilter{Code: ret, K: deny}, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW})
	prog := unix.SockFprog{Len: uint16(len(f)), Filter: &f[0]}
	err := unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&prog)), 0, 0)
	runtime.KeepAlive(f)
	return err
}
