package cachemount

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

func CheckScratch() error {
	_, err := exec.LookPath("/usr/bin/hdiutil")
	return err
}

func mountScratch(ctx context.Context, dir, target string, plan DiskPlan) (func() error, error) {
	image := filepath.Join(dir, "scratch.sparseimage")
	hdi := "/usr/bin/hdiutil"
	if out, err := exec.CommandContext(ctx, hdi, "create", "-size", strconv.FormatInt(plan.ImageBytes, 10)+"b", "-type", "SPARSE", "-fs", "HFSX", "-volname", "basalt-cache", image).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("create bounded cache disk: %w: %s", err, out)
	}
	if out, err := exec.CommandContext(ctx, hdi, "attach", "-nobrowse", "-noautoopen", "-mountpoint", target, image).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("attach bounded cache disk: %w: %s", err, out)
	}
	return func() error { return recoverScratch(dir) }, nil
}
func recoverScratch(dir string) error {
	target := filepath.Join(dir, "tree")
	tree, err := os.Stat(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	parent, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if tree.Sys().(*syscall.Stat_t).Dev == parent.Sys().(*syscall.Stat_t).Dev {
		return nil
	}
	if out, err := exec.Command("/usr/bin/hdiutil", "detach", target).CombinedOutput(); err != nil {
		return fmt.Errorf("detach bounded cache disk: %w: %s", err, out)
	}
	return nil
}
