package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/sys/unix"
)

func (a *guestAgent) quiesce(ctx context.Context) (err error) {
	dir := filepath.Join(a.cg, "policy-workloads")
	freezer := filepath.Join(dir, "cgroup.freeze")
	if err = os.WriteFile(freezer, []byte("1"), 0600); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.WriteFile(freezer, []byte("0"), 0600))
		}
	}()
	if err = waitCgroupEvent(ctx, dir, "frozen 1\n", 2*time.Millisecond); err != nil {
		return err
	}
	paths := []string{"/"}
	if a.hasCache {
		paths = append(paths, guestCacheBase)
	}
	if err = syncFS(paths...); err != nil {
		return err
	}
	a.quiesced, a.closing = true, true
	return nil
}

func (a *guestAgent) postRestore(data []byte) error {
	if !a.quiesced {
		return errors.New("guest is not quiesced")
	}
	var req rpc.PostRestore
	if err := json.Unmarshal(data, &req); err != nil {
		return err
	}
	if len(req.Entropy) != 32 || req.CacheSeq <= a.retiredSeq || req.UnixNano <= 0 {
		return errors.New("invalid restore entropy, time or cache sequence")
	}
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
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.RNDADDENTROPY, uintptr(unsafe.Pointer(&pool))); errno != 0 {
		return errno
	}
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
	if err := os.WriteFile(filepath.Join(a.cg, "policy-workloads", "cgroup.freeze"), []byte("0"), 0600); err != nil {
		return err
	}
	a.retiredSeq = req.CacheSeq
	a.quiesced, a.closing = false, false
	return nil
}
