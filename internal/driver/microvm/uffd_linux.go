package microvm

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/hejw/basalt/internal/core/netutil"
	"golang.org/x/sys/unix"
)

// Wire format sent by Firecracker with the registered userfaultfd (SCM_RIGHTS).
type uffdRegion struct {
	Base       uint64 `json:"base_host_virt_addr"`
	Size       uint64 `json:"size"`
	Offset     uint64 `json:"offset"`
	Page       uint64 `json:"page_size"`
	LegacyPage uint64 `json:"page_size_kib"`
}
type pageServer struct {
	listener   *net.UnixListener
	memory     *os.File
	hotPath    string
	mu         sync.Mutex
	socket     *net.UnixConn
	closed     bool
	done       chan struct{}
	faults     atomic.Uint64
	prefetched atomic.Uint64
	started    time.Time
}

func startPageServer(jail, path string, failed func(error)) (*pageServer, error) {
	mem, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	l, err := netutil.PrivateListener(filepath.Join(jail, "pages.sock"), vmmUID)
	if err != nil {
		mem.Close()
		return nil, err
	}
	p := &pageServer{
		listener: l.(*net.UnixListener),
		memory:   mem,
		hotPath:  filepath.Join(filepath.Dir(path), "hotpages.bin"),
		done:     make(chan struct{}),
		started:  time.Now(),
	}
	go func() {
		defer close(p.done)
		if err := p.serve(); err != nil {
			p.mu.Lock()
			closed := p.closed
			p.mu.Unlock()
			if !closed {
				failed(err)
			}
		}
	}()
	return p, nil
}
func (p *pageServer) Faults() uint64                 { return p.faults.Load() }
func (p *pageServer) Stats() (faults, prefetched uint64) { return p.faults.Load(), p.prefetched.Load() }

func (p *pageServer) Close() error {
	p.mu.Lock()
	p.closed = true
	p.listener.Close()
	if p.socket != nil {
		p.socket.Close()
	}
	p.mu.Unlock()
	<-p.done
	return p.memory.Close()
}
func (p *pageServer) serve() error {
	c, err := p.listener.AcceptUnix()
	if err != nil {
		return err
	}
	defer c.Close()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.socket = c
	p.mu.Unlock()
	buf := make([]byte, 64<<10)
	rights := make([]byte, unix.CmsgSpace(4))
	n, o, flags, _, err := c.ReadMsgUnix(buf, rights)
	if err != nil {
		return err
	}
	msgs, err := unix.ParseSocketControlMessage(rights[:o])
	if err != nil || len(msgs) != 1 {
		return errors.New("missing Firecracker userfaultfd")
	}
	fds, err := unix.ParseUnixRights(&msgs[0])
	if err != nil {
		return err
	}
	for _, fd := range fds {
		defer unix.Close(fd)
	}
	if len(fds) != 1 || flags&(unix.MSG_CTRUNC|unix.MSG_TRUNC) != 0 {
		return errors.New("invalid Firecracker page service handshake")
	}
	fd := fds[0]
	unix.CloseOnExec(fd)
	if err := unix.SetNonblock(fd, true); err != nil {
		return err
	}
	var regions []uffdRegion
	if err := json.Unmarshal(buf[:n], &regions); err != nil {
		return err
	}
	info, err := p.memory.Stat()
	if err != nil {
		return err
	}
	var maxPage uint64
	for i := range regions {
		r := &regions[i]
		if r.Page == 0 && r.LegacyPage > 0 && r.LegacyPage <= (2<<20)>>10 {
			r.Page = r.LegacyPage << 10
		}
		if r.Page == 0 || r.Page > 2<<20 || r.Page&(r.Page-1) != 0 || r.Base%r.Page != 0 || r.Size%r.Page != 0 || r.Offset > uint64(info.Size()) || r.Size > uint64(info.Size())-r.Offset {
			return errors.New("invalid Firecracker memory region")
		}
		if r.Page > maxPage {
			maxPage = r.Page
		}
	}
	pageBuf := make([]byte, maxPage)
	// Prefetch recorded working-set pages before entering the fault poll loop.
	var hasHot bool
	if p.hotPath != "" {
		if raw, err := os.ReadFile(p.hotPath); err == nil && len(raw) > 0 && len(raw)%8 == 0 && len(raw)/8 <= 65536 {
			hasHot = true
			for i := 0; i < len(raw); i += 8 {
				fileOff := binary.LittleEndian.Uint64(raw[i : i+8])
				for _, r := range regions {
					if fileOff < r.Offset || fileOff-r.Offset >= r.Size {
						continue
					}
					rel := (fileOff - r.Offset) &^ (r.Page - 1)
					page := pageBuf[:r.Page]
					if _, err := p.memory.ReadAt(page, int64(r.Offset+rel)); err != nil {
						break
					}
					arg := struct {
						Dst, Src, Len, Mode uint64
						Copied              int64
					}{Dst: r.Base + rel, Src: uint64(uintptr(unsafe.Pointer(&page[0]))), Len: r.Page}
					_, _, eno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), 0xc028aa03, uintptr(unsafe.Pointer(&arg)))
					runtime.KeepAlive(page)
					if eno == 0 {
						p.prefetched.Add(1)
					}
					break
				}
			}
		}
	}
	var recorded []uint64
	defer func() {
		if !hasHot && len(recorded) > 0 && p.hotPath != "" {
			buf := make([]byte, len(recorded)*8)
			for i, off := range recorded {
				binary.LittleEndian.PutUint64(buf[i*8:], off)
			}
			tmp := p.hotPath + ".tmp"
			if os.WriteFile(tmp, buf, 0600) == nil {
				_ = os.Rename(tmp, p.hotPath)
			}
		}
	}()
	event := make([]byte, 32)
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		p.mu.Lock()
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return nil
		}
		n, err := unix.Poll(poll, 100)
		if err == unix.EINTR || n == 0 && err == nil {
			continue
		}
		if err != nil {
			return err
		}
		n, err = unix.Read(fd, event)
		if err == unix.EAGAIN || err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if n != len(event) || event[0] != 0x12 {
			return errors.New("unexpected userfaultfd event")
		}
		addr := binary.NativeEndian.Uint64(event[16:24])
		found := false
		for _, r := range regions {
			if addr < r.Base || addr-r.Base >= r.Size {
				continue
			}
			base := addr &^ (r.Page - 1)
			page := pageBuf[:r.Page]
			if _, err := p.memory.ReadAt(page, int64(r.Offset+base-r.Base)); err != nil {
				return err
			}
			// _IOWR(UFFDIO, _UFFDIO_COPY, struct uffdio_copy), linux/userfaultfd.h
			arg := struct {
				Dst, Src, Len, Mode uint64
				Copied              int64
			}{Dst: base, Src: uint64(uintptr(unsafe.Pointer(&page[0]))), Len: r.Page}
			_, _, eno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), 0xc028aa03, uintptr(unsafe.Pointer(&arg)))
			runtime.KeepAlive(page)
			if eno != 0 && eno != unix.EEXIST {
				return fmt.Errorf("UFFDIO_COPY: %w", eno)
			}
			if eno == 0 && arg.Copied != int64(r.Page) {
				return io.ErrShortWrite
			}
			p.faults.Add(1)
			if !hasHot && len(recorded) < 4096 && time.Since(p.started) <= 5*time.Second {
				recorded = append(recorded, r.Offset+base-r.Base)
			}
			found = true
			break
		}
		if !found {
			return errors.New("userfaultfd address outside registered guest RAM")
		}
	}
}
