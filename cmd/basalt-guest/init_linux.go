package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/sys/unix"
)

// PID 1 supervises a separate copy of the RPC service. Only PID 1 waits for
// adopted grandchildren, so orphan cleanup cannot consume an exec.Cmd's status.
func guestInit() error {
	if err := mountGuest(); err != nil {
		return err
	}
	children, stops := make(chan os.Signal, 1), make(chan os.Signal, 1)
	signal.Notify(children, syscall.SIGCHLD)
	signal.Notify(stops, syscall.SIGTERM, syscall.SIGINT, syscall.SIGUSR1)
	defer signal.Stop(children)
	defer signal.Stop(stops)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(pair[0])
	control := os.NewFile(uintptr(pair[1]), "pid1-control")
	service, err := os.StartProcess("/proc/self/exe", []string{"basalt-guest", "serve"}, &os.ProcAttr{
		Env: []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "BASALT_PID1_SERVICE=1"}, Files: []*os.File{os.Stdin, os.Stdout, os.Stderr, control},
	})
	control.Close()
	if err != nil {
		return err
	}
	servicePID := service.Pid
	_ = service.Release()
	shutdown := make(chan *os.File, 1)
	go func() {
		oob := make([]byte, unix.CmsgSpace(4))
		var n int
		var e error
		for {
			_, n, _, _, e = unix.Recvmsg(pair[0], make([]byte, 1), oob, unix.MSG_CMSG_CLOEXEC)
			if !errors.Is(e, unix.EINTR) {
				break
			}
		}
		if e != nil || n == 0 {
			return
		}
		msgs, e := unix.ParseSocketControlMessage(oob[:n])
		if e != nil || len(msgs) != 1 {
			return
		}
		fds, e := unix.ParseUnixRights(&msgs[0])
		if e == nil && len(fds) == 1 {
			shutdown <- os.NewFile(uintptr(fds[0]), "shutdown-vsock")
		}
	}()
	for {
		select {
		case reply := <-shutdown:
			return shutdownGuest(reply)
		case <-stops:
			return shutdownGuest(nil)
		case <-children:
		}
		for count := 0; count < 64; count++ {
			var status unix.WaitStatus
			pid, err := unix.Wait4(-1, &status, unix.WNOHANG, nil)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if pid == servicePID {
				return fmt.Errorf("guest service exited unexpectedly, wait status %d", status)
			}
			if pid <= 0 {
				break
			}
			if count == 63 {
				select {
				case children <- syscall.SIGCHLD:
				default:
				}
			}
		}
	}
}

func handoffShutdown(conn net.Conn) error {
	c, ok := conn.(syscall.Conn)
	if !ok {
		return errors.New("shutdown requires a vsock descriptor")
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var send error
	err = raw.Control(func(fd uintptr) {
		rights := unix.UnixRights(int(fd))
		for {
			send = unix.Sendmsg(3, []byte{1}, rights, nil, 0)
			if !errors.Is(send, unix.EINTR) {
				break
			}
		}
	})
	return errors.Join(err, send)
}

func mountGuest() error {
	for _, m := range []struct {
		path, kind, data string
		flags            uintptr
	}{
		{"/proc", "proc", "", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC},
		{"/sys", "sysfs", "", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC},
		{"/dev", "devtmpfs", "mode=0755", unix.MS_NOSUID},
		{"/dev/pts", "devpts", "mode=0620,ptmxmode=0666", unix.MS_NOSUID | unix.MS_NOEXEC},
		{"/dev/shm", "tmpfs", "mode=1777,size=64m", unix.MS_NOSUID | unix.MS_NODEV},
		{"/run", "tmpfs", "mode=0755", unix.MS_NOSUID | unix.MS_NODEV},
		{"/sys/fs/cgroup", "cgroup2", "", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC},
	} {
		if err := os.MkdirAll(m.path, 0755); err != nil {
			return err
		}
		if err := unix.Mount(m.kind, m.path, m.kind, m.flags, m.data); err != nil && !errors.Is(err, unix.EBUSY) {
			return fmt.Errorf("mount %s: %w", m.path, err)
		}
	}
	for name, target := range map[string]string{"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2"} {
		if err := os.Symlink(target, "/dev/"+name); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	if err := unix.Sethostname([]byte("sandbox")); err != nil {
		return err
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	iface, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err = unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, iface); err != nil {
		return err
	}
	iface.SetUint16(iface.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, iface)
}

func requestGuestShutdown() error {
	if os.Getenv("BASALT_PID1_SERVICE") == "1" {
		return unix.Kill(1, unix.SIGUSR1)
	}
	// An upgraded service can also run inside a previous systemd-based template.
	return exec.Command("/usr/bin/systemctl", "--no-block", "reboot").Run()
}

// Unmount nested workload mounts first and release the overlay before its lower image.
func shutdownMounts(mountinfo string) []string {
	var targets []string
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, root := range []string{mergedImage, imageMount, guestCacheBase, "/run/basalt-caches"} {
		start := len(targets)
		for line := range strings.SplitSeq(mountinfo, "\n") {
			fields := strings.Fields(line)
			if len(fields) > 5 && (fields[4] == root || strings.HasPrefix(fields[4], root+"/")) {
				targets = append(targets, unescape.Replace(fields[4]))
			}
		}
		slices.SortFunc(targets[start:], func(a, b string) int { return len(b) - len(a) })
	}
	return targets
}

func sealGuest() error {
	// The supervisor drains tool RPCs before asking for shutdown. Terminate
	// the remaining service and all orphans before sealing the writable disk.
	if err := unix.Kill(-1, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	for {
		_, err := unix.Wait4(-1, nil, 0, nil)
		if errors.Is(err, unix.ECHILD) {
			break
		}
		if err != nil && !errors.Is(err, unix.EINTR) {
			return err
		}
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	for _, target := range shutdownMounts(string(mounts)) {
		if err := unix.Unmount(target, 0); err != nil {
			return fmt.Errorf("unmount %s: %w", target, err)
		}
	}
	unix.Sync()
	if err := unix.Mount("", "/", "", unix.MS_REMOUNT|unix.MS_RDONLY, ""); err != nil {
		return fmt.Errorf("seal root disk: %w", err)
	}
	return nil
}

func shutdownGuest(reply *os.File) error {
	sealErr := sealGuest()
	if reply != nil {
		res := rpc.Result{Stdout: rpc.Sealed}
		if sealErr != nil {
			res = rpc.Result{Error: sealErr.Error()}
		}
		data, err := json.Marshal(res)
		if err == nil {
			_ = reply.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_, err = fmt.Fprintf(reply, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(data), data)
		}
		if err == nil {
			// The client closes this one-shot connection after reading Content-Length.
			deadline := time.Now().Add(2 * time.Second)
			fds := []unix.PollFd{{Fd: int32(reply.Fd()), Events: unix.POLLRDHUP}}
			for remaining := time.Until(deadline); remaining > 0; remaining = time.Until(deadline) {
				_, e := unix.Poll(fds, int((remaining+time.Millisecond-1)/time.Millisecond))
				if !errors.Is(e, unix.EINTR) {
					break
				}
			}
		}
		reply.Close()
	}
	if sealErr != nil {
		fmt.Fprintln(os.Stderr, sealErr)
	}
	// ARM KVM and Virtualization.framework implement PSCI system power-off.
	// Firecracker on x86 exits on an i8042 reset (reboot=k).
	if runtime.GOARCH == "arm64" {
		return unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF)
	}
	return unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART)
}
