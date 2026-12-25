package microvm

import (
	"context"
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
	"github.com/hejw/basalt/internal/snapshot"
	"golang.org/x/sys/unix"
)

type uffdRegion struct {
	Base       uint64 `json:"base_host_virt_addr"`
	Size       uint64 `json:"size"`
	Offset     uint64 `json:"offset"`
	Page       uint64 `json:"page_size"`
	LegacyPage uint64 `json:"page_size_kib"`
}

type pageServer struct {
	listener           *net.UnixListener
	memory             PageSource
	hotPath            string
	mu                 sync.Mutex
	socket             *net.UnixConn
	closed             bool
	done               chan struct{}
	faults, prefetched atomic.Uint64
	started            time.Time
}

func startPageServer(jail, path string, failed func(error)) (*pageServer, error) {
	src, err := OpenFilePageSource(path)
	if err != nil {
		return nil, err
	}
	return startPageServerWithSource(jail, src, filepath.Join(filepath.Dir(path), "hotpages.bin"), failed)
}

func startPageServerWithSource(jail string, src PageSource, hotPath string, failed func(error)) (*pageServer, error) {
	l, err := netutil.PrivateListener(filepath.Join(jail, "pages.sock"), vmmUID)
	if err != nil {
		_ = src.Close()
		return nil, err
	}
	p := &pageServer{listener: l.(*net.UnixListener), memory: src, hotPath: hotPath, done: make(chan struct{}), started: time.Now()}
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

func (p *pageServer) Faults() uint64                     { return p.faults.Load() }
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
	buf, rights := make([]byte, 64<<10), make([]byte, unix.CmsgSpace(4))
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
	if err = unix.SetNonblock(fd, true); err != nil {
		return err
	}
	var regions []uffdRegion
	if err = json.Unmarshal(buf[:n], &regions); err != nil {
		return err
	}
	memSize := uint64(p.memory.Size())
	var maxPage uint64
	for i := range regions {
		r := &regions[i]
		if r.Page == 0 && r.LegacyPage > 0 && r.LegacyPage <= (2<<20)>>10 {
			r.Page = r.LegacyPage << 10
		}
		if r.Page == 0 || r.Page > 2<<20 || r.Page&(r.Page-1) != 0 || r.Base%r.Page != 0 || r.Size%r.Page != 0 || r.Offset > memSize || r.Size > memSize-r.Offset {
			return errors.New("invalid Firecracker memory region")
		}
		maxPage = max(maxPage, r.Page)
	}
	pageBuf := make([]byte, maxPage)
	copyPage := func(dst uint64, page []byte) (int64, unix.Errno) {
		arg := struct {
			Dst, Src, Len, Mode uint64
			Copied              int64
		}{Dst: dst, Src: uint64(uintptr(unsafe.Pointer(&page[0]))), Len: uint64(len(page))}
		_, _, eno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), 0xc028aa03, uintptr(unsafe.Pointer(&arg)))
		runtime.KeepAlive(page)
		return arg.Copied, eno
	}
	var hasHot bool
	if p.hotPath != "" {
		if raw, err := os.ReadFile(p.hotPath); err == nil && len(raw) > 0 && len(raw)%8 == 0 && len(raw)/8 <= 65536 {
			hasHot = true
			chunkIndices := make([]uint32, 0, len(raw)/8)
			for i := 0; i < len(raw); i += 8 {
				chunkIndices = append(chunkIndices, uint32(binary.LittleEndian.Uint64(raw[i:i+8])/uint64(snapshot.DefaultChunkSize)))
			}
			p.memory.PrefetchChunks(context.Background(), chunkIndices)
			for i := 0; i < len(raw); i += 8 {
				fileOff := binary.LittleEndian.Uint64(raw[i : i+8])
				for _, r := range regions {
					if fileOff < r.Offset || fileOff-r.Offset >= r.Size {
						continue
					}
					rel := (fileOff - r.Offset) &^ (r.Page - 1)
					page := pageBuf[:r.Page]
					if _, err := p.memory.ReadAt(page, int64(r.Offset+rel)); err == nil {
						if _, eno := copyPage(r.Base+rel, page); eno == 0 {
							p.prefetched.Add(1)
						}
					}
					break
				}
			}
		}
	}
	var recorded []uint64
	defer func() {
		if !hasHot && len(recorded) > 0 && p.hotPath != "" {
			out := make([]byte, len(recorded)*8)
			for i, off := range recorded {
				binary.LittleEndian.PutUint64(out[i*8:], off)
			}
			if tmp := p.hotPath + ".tmp"; os.WriteFile(tmp, out, 0600) == nil {
				_ = os.Rename(tmp, p.hotPath)
			}
		}
	}()
	event, poll := make([]byte, 32), []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		p.mu.Lock()
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return nil
		}
		if n, err = unix.Poll(poll, 100); err == unix.EINTR || n == 0 && err == nil {
			continue
		} else if err != nil {
			return err
		}
		if n, err = unix.Read(fd, event); err == unix.EAGAIN || err == unix.EINTR {
			continue
		} else if err != nil {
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
			if _, err = p.memory.ReadAt(page, int64(r.Offset+base-r.Base)); err != nil {
				return err
			}
			copied, eno := copyPage(base, page)
			if eno != 0 && eno != unix.EEXIST {
				return fmt.Errorf("UFFDIO_COPY: %w", eno)
			}
			if eno == 0 && copied != int64(r.Page) {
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
