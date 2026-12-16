package cachemount

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/diskquota"
	"golang.org/x/sys/unix"
)

func CheckScratch() error {
	if os.Geteuid() == 0 {
		for _, tool := range []string{"mke2fs", "mount"} {
			if _, err := exec.LookPath(tool); err != nil {
				return err
			}
		}
		return nil
	}
	if err := unix.Access("/dev/fuse", unix.R_OK|unix.W_OK); err != nil {
		return fmt.Errorf("rootless dependency cache requires /dev/fuse: %w", err)
	}
	for _, tool := range []string{"mke2fs", "fuse2fs", "fusermount3"} {
		if _, err := exec.LookPath(tool); err != nil {
			return fmt.Errorf("rootless dependency cache: %w", err)
		}
	}
	return nil
}

func mountScratch(ctx context.Context, dir, target string, plan DiskPlan) (func() error, error) {
	bytes := plan.ImageBytes
	if bytes%(1<<30) == 0 && (bytes>>30)*65536 >= plan.Inodes && diskquota.Supported(target) {
		if err := diskquota.Assign(target, int(bytes>>30)); err != nil {
			return nil, err
		}
		return func() error { return diskquota.Remove(target, func() error { return filetree.RemoveTree(target) }) }, nil
	}
	image := filepath.Join(dir, "scratch.ext4")
	f, err := os.OpenFile(image, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	if err = errors.Join(f.Truncate(bytes), f.Close()); err != nil {
		return nil, err
	}
	if out, err := exec.CommandContext(ctx, "mke2fs", plan.Ext4Args(image, os.Geteuid(), os.Getegid())...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("create bounded cache disk: %w: %s", err, out)
	}
	if os.Geteuid() != 0 {
		if out, err := exec.CommandContext(ctx, "fuse2fs", image, target, "-o", "nosuid,nodev").CombinedOutput(); err != nil {
			return nil, fmt.Errorf("mount rootless cache disk: %w: %s", err, out)
		}
	} else if out, err := exec.CommandContext(ctx, "mount", "-t", "ext4", "-o", "loop,nosuid,nodev", image, target).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("mount bounded cache disk: %w: %s", err, out)
	}
	if err := CheckCapacity(target, uint64(plan.DataBytes), uint64(plan.Inodes-32)); err != nil {
		return nil, errors.Join(err, recoverScratch(dir))
	}
	return func() error { return recoverScratch(dir) }, nil
}

// Ext4Args sizes the block groups so their inode bitmaps cover every planned entry.
func (plan DiskPlan) Ext4Args(image string, uid, gid int) []string {
	const blockSize = 4096
	const bitmapBits = blockSize * 8
	groups := (plan.Inodes + bitmapBits - 1) / bitmapBits
	blocksPerGroup := int64(bitmapBits)
	for blocksPerGroup > 256 && plan.ImageBytes/blockSize < groups*blocksPerGroup {
		blocksPerGroup /= 2
	}
	return []string{"-q", "-t", "ext4", "-F", "-m", "0", "-b", "4096",
		"-g", strconv.FormatInt(blocksPerGroup, 10), "-N", strconv.FormatInt(plan.Inodes, 10),
		"-E", fmt.Sprintf("root_owner=%d:%d", uid, gid), image}
}

// CheckCapacity verifies the usable filesystem after formatting and mounting.
func CheckCapacity(path string, bytes, inodes uint64) error {
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return err
	}
	if fs.Bavail*uint64(fs.Bsize) < bytes || fs.Ffree < inodes {
		return fmt.Errorf("insufficient formatted cache capacity: need %d bytes and %d inodes, have %d and %d", bytes, inodes, fs.Bavail*uint64(fs.Bsize), fs.Ffree)
	}
	return nil
}

func recoverScratch(dir string) error {
	target := filepath.Join(dir, "tree")
	if _, err := os.Stat(filepath.Join(dir, "scratch.ext4")); errors.Is(err, os.ErrNotExist) {
		if diskquota.Supported(target) {
			return diskquota.Remove(target, func() error { return filetree.RemoveTree(target) })
		}
		return nil
	} else if err != nil {
		return err
	}
	var parent, tree unix.Stat_t
	if err := unix.Stat(dir, &parent); err != nil {
		return err
	}
	if err := unix.Stat(target, &tree); !errors.Is(err, unix.ENOTCONN) {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if tree.Dev == parent.Dev {
			return nil
		}
	}
	if os.Geteuid() != 0 {
		if out, err := exec.Command("fusermount3", "-u", target).CombinedOutput(); err != nil {
			return fmt.Errorf("unmount cache: %w: %s", err, out)
		}
		return nil
	}
	return unix.Unmount(target, 0)
}
