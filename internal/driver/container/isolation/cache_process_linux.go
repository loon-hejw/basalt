package isolation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"

	"github.com/hejw/basalt/internal/cachemount"
	"golang.org/x/sys/unix"
)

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
	b, oob := make([]byte, 4096), make([]byte, unix.CmsgSpace(4*4))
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
	defer context.AfterFunc(ctx, func() { conn.Close() })()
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
			defer context.AfterFunc(ctx, func() { peer.Close() })()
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
				if end := <-finished; end.err != nil {
					return end.err
				} else if end.publish {
					return set.Publish()
				}
				return nil
			}()
			msg := "ok"
			if reply = errors.Join(reply, set.Close()); reply != nil {
				msg = reply.Error()
			}
			_, _ = peer.Write([]byte(msg))
		})
	}
}

const CacheMountCommand = "__process_cache_mounts"

func sendCheckoutMounts(ctx context.Context, peer *net.UnixConn, entries []cachemount.Lease) error {
	if os.Geteuid() == 0 {
		return writeMountFiles(peer, entries)
	}
	f, err := peer.File()
	if err != nil {
		return err
	}
	defer f.Close()
	attr := &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWUSER | unix.CLONE_NEWNS, GidMappingsEnableSetgroups: false,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Geteuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getegid(), Size: 1}},
	}
	cmd, err := selfCommand(ctx, CacheMountCommand, "BASALT_CACHE_MOUNTS", entries, nil, attr, f)
	if err != nil {
		return err
	}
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
