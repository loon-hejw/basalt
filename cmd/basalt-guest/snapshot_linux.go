package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/sys/unix"
)

func (g *guestGate) quiesce(ctx context.Context, cg string, cache bool) (err error) {
	dir := filepath.Join(cg, "policy-workloads")
	freezer := filepath.Join(dir, "cgroup.freeze")
	if err = os.WriteFile(freezer, []byte("1"), 0600); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.WriteFile(freezer, []byte("0"), 0600))
		}
	}()
	for {
		state, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
		if err != nil {
			return err
		}
		if strings.Contains(string(state), "frozen 1\n") {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Millisecond):
		}
	}
	paths := []string{"/"}
	if cache {
		paths = append(paths, guestCacheBase)
	}
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		if err = errors.Join(unix.Syncfs(int(f.Fd())), f.Close()); err != nil {
			return err
		}
	}
	g.quiesced, g.closing = true, true
	return nil
}

func (g *guestGate) postRestore(cg string, data []byte) error {
	if !g.quiesced {
		return errors.New("guest is not quiesced")
	}
	var req rpc.PostRestore
	if err := json.Unmarshal(data, &req); err != nil {
		return err
	}
	if len(req.Entropy) != 32 || req.CacheSeq <= g.retiredSeq || req.UnixNano <= 0 {
		return errors.New("invalid restore entropy, time or cache sequence")
	}
	// Linux struct rand_pool_info has two int fields followed by inline data.
	var pool struct {
		Bits, Size int32
		Data       [32]byte
	}
	pool.Bits, pool.Size = 256, 32
	copy(pool.Data[:], req.Entropy)
	fd, err := unix.Open("/dev/random", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.RNDADDENTROPY, uintptr(unsafe.Pointer(&pool)))
	if errno != 0 {
		return errno
	}
	// Make the new entropy effective before any frozen workload can draw
	// from the kernel RNG state inherited from the snapshot.
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.RNDRESEEDCRNG, 0); errno != 0 {
		return errno
	}
	tv := unix.NsecToTimeval(req.UnixNano)
	if err := unix.Settimeofday(&tv); err != nil {
		return err
	}
	if p := activePolicy.Load(); p != nil && len(p.Secrets) > 0 {
		if len(req.CA) == 0 {
			return errors.New("missing restored proxy CA")
		}
		if err := policy.WriteTrustBundle(policy.GuestCA, req.CA); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(cg, "policy-workloads", "cgroup.freeze"), []byte("0"), 0600); err != nil {
		return err
	}
	g.retiredSeq = req.CacheSeq
	g.quiesced, g.closing = false, false
	return nil
}
