package isolation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"github.com/hejw/basalt/internal/cachemount"
	"golang.org/x/sys/unix"
)

// Each checkout has its own connected endpoint. Closing it discards an
// unfinished checkout, including when the namespace or its caller disappears.
func ProcessSocketPair() (*os.File, *os.File, error) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	return os.NewFile(uintptr(pair[0]), "checkout local"), os.NewFile(uintptr(pair[1]), "checkout peer"), nil
}

func packetConn(f *os.File) (*net.UnixConn, error) {
	c, err := net.FileConn(f)
	if err != nil {
		return nil, err
	}
	return c.(*net.UnixConn), nil
}
func recvFiles(conn *net.UnixConn) (string, []*os.File, error) {
	b := make([]byte, 4096)
	oob := make([]byte, unix.CmsgSpace(4*4))
	n, on, flags, _, err := conn.ReadMsgUnix(b, oob)
	if err != nil {
		return "", nil, err
	}
	var files []*os.File
	msgs, err := unix.ParseSocketControlMessage(oob[:on])
	for _, msg := range msgs {
		rights, e := unix.ParseUnixRights(&msg)
		if e != nil {
			err = e
			break
		}
		for _, fd := range rights {
			unix.CloseOnExec(fd)
			files = append(files, os.NewFile(uintptr(fd), "cache checkout"))
		}
	}
	if flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
		err = errors.New("invalid cache checkout packet")
	}
	if err != nil {
		for _, f := range files {
			f.Close()
		}
		return "", nil, err
	}
	return string(b[:n]), files, nil
}
func requestCacheFiles(ctx context.Context, channel *os.File) ([]*os.File, func(int) error, error) {
	local, peer, err := ProcessSocketPair()
	if err != nil {
		return nil, nil, err
	}
	defer peer.Close()
	conn, err := packetConn(local)
	local.Close()
	if err != nil {
		return nil, nil, err
	}
	if err = unix.Sendmsg(int(channel.Fd()), []byte{1}, unix.UnixRights(int(peer.Fd())), nil, 0); err != nil {
		conn.Close()
		return nil, nil, err
	}
	cancel := context.AfterFunc(ctx, func() { conn.Close() })
	msg, files, err := recvFiles(conn)
	cancel()
	if err == nil && msg != "ok" {
		err = fmt.Errorf("acquire process cache: %s", msg)
	}
	if err != nil {
		conn.Close()
		for _, f := range files {
			f.Close()
		}
		return nil, nil, err
	}
	return files, func(code int) error {
		defer conn.Close()
		status := byte(0)
		if code == 0 {
			status = 1
		}
		if _, err := conn.Write([]byte{status}); err != nil {
			return err
		}
		reply := make([]byte, 4096)
		n, err := conn.Read(reply)
		if err != nil {
			return err
		}
		if string(reply[:n]) != "ok" {
			return errors.New(string(reply[:n]))
		}
		return nil
	}, nil
}

func ServeProcessCaches(ctx context.Context, channel *os.File, acquire func(context.Context) (*cachemount.Set, error)) error {
	conn, err := packetConn(channel)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		_, peers, err := recvFiles(conn)
		if err != nil {
			return err
		}
		if len(peers) != 1 {
			for _, p := range peers {
				p.Close()
			}
			return errors.New("invalid checkout request")
		}
		wg.Go(func() {
			defer peers[0].Close()
			peer, e := packetConn(peers[0])
			if e != nil {
				return
			}
			defer peer.Close()
			checkout, cancel := context.WithCancel(ctx)
			defer cancel()
			abandon := context.AfterFunc(ctx, func() { peer.Close() })
			defer abandon()
			type outcome struct {
				publish bool
				err     error
			}
			finished := make(chan outcome, 1)
			go func() {
				var status [1]byte
				_, err := peer.Read(status[:])
				if err != nil {
					cancel()
				}
				finished <- outcome{status[0] == 1, err}
			}()
			set, e := acquire(checkout)
			if e != nil {
				_, _ = peer.Write([]byte(e.Error()))
				return
			}
			reply := func() error {
				if err := sendCheckoutMounts(ctx, peer, set.Entries); err != nil {
					return err
				}
				end := <-finished
				if end.err != nil {
					return end.err
				}
				if end.publish {
					return set.Publish()
				}
				return nil
			}()
			reply = errors.Join(reply, set.Close())
			msg := "ok"
			if reply != nil {
				msg = reply.Error()
			}
			_, _ = peer.Write([]byte(msg))
		})
	}
}

const CacheMountCommand = "__process_cache_mounts"

// A rootless owner can clone mounts in a private user namespace. The clone
// retains the filesystem's enforced checkout quota and the original owner map.
func sendCheckoutMounts(ctx context.Context, peer *net.UnixConn, entries []cachemount.Lease) error {
	if os.Geteuid() == 0 {
		return writeMountFiles(peer, entries)
	}
	f, err := peer.File()
	if err != nil {
		return err
	}
	defer f.Close()
	args, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "/proc/self/exe", CacheMountCommand)
	cmd.Env = []string{"BASALT_CACHE_MOUNTS=" + string(args)}
	cmd.ExtraFiles = []*os.File{f}
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWUSER | unix.CLONE_NEWNS, UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Geteuid(), Size: 1}}, GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getegid(), Size: 1}}, GidMappingsEnableSetgroups: false}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("prepare rootless checkout mount: %w: %s", err, out)
	}
	return nil
}
func CacheMountInit() error {
	if os.Geteuid() != 0 {
		return errors.New("expected checkout user namespace")
	}
	var entries []cachemount.Lease
	if err := json.Unmarshal([]byte(os.Getenv("BASALT_CACHE_MOUNTS")), &entries); err != nil {
		return err
	}
	f := os.NewFile(3, "checkout channel")
	defer f.Close()
	conn, err := packetConn(f)
	if err != nil {
		return err
	}
	defer conn.Close()
	return writeMountFiles(conn, entries)
}
func writeMountFiles(peer *net.UnixConn, entries []cachemount.Lease) error {
	var fds []int
	defer func() {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
	}()
	for _, entry := range entries {
		fd, err := unix.OpenTree(unix.AT_FDCWD, entry.Dir, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_SYMLINK_NOFOLLOW)
		if err != nil {
			return err
		}
		fds = append(fds, fd)
		attrs := uint64(unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV | unix.MOUNT_ATTR_NOEXEC)
		if entry.Mode == "readonly" {
			attrs |= unix.MOUNT_ATTR_RDONLY
		}
		if err = unix.MountSetattr(fd, "", unix.AT_EMPTY_PATH, &unix.MountAttr{Attr_set: attrs}); err != nil {
			return err
		}
	}
	_, _, err := peer.WriteMsgUnix([]byte("ok"), unix.UnixRights(fds...), nil)
	return err
}
