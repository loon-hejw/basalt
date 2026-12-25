package diskquota

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestIndependentXFSProjects(t *testing.T) {
	must := func(err error) { t.Helper(); if err != nil { t.Fatal(err) } }
	mount := os.Getenv("BASALT_TEST_XFS")
	if mount == "" {
		t.Skip("set BASALT_TEST_XFS to a scratch XFS mount with project quotas")
	}
	var fs unix.Statfs_t
	must(unix.Statfs(mount, &fs))
	if fs.Bavail*uint64(fs.Bsize) < 1200<<20 {
		t.Fatal("fixture needs at least 1200 MiB free to distinguish the quota from a full filesystem")
	}
	project := func() string {
		t.Helper()
		dir, err := os.MkdirTemp(mount, "basalt-quota-")
		must(err)
		t.Cleanup(func() {
			if err := Remove(dir, func() error { return os.RemoveAll(dir) }); err != nil {
				t.Error(err)
			}
		})
		must(Assign(dir, 1))
		return dir
	}
	first, second := project(), project()
	f, err := os.Create(filepath.Join(first, "workspace-data"))
	must(err)
	defer f.Close()
	var attrs, attrs2 attributes
	must(ioctl(int(f.Fd()), fsGetXAttr, &attrs))
	subdir := filepath.Join(first, "nested")
	must(os.Mkdir(subdir, 0700))
	link := filepath.Join(mount, filepath.Base(first)+"-link")
	must(os.Symlink(subdir, link))
	must(Remove(link, func() error { return os.Remove(link) }))
	must(Remove(subdir+"/", func() error { return os.Remove(subdir) }))
	failure := errors.New("cleanup interrupted")
	if err := Remove(first, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	var limits, released diskQuota
	must(quota(int(f.Fd()), getQuota, uintptr(attrs.Project), unsafe.Pointer(&limits)))
	if limits.InodeHard != 65536 || limits.Hard != 1<<21 {
		t.Fatalf("unexpected XFS block/inode limits: %d/%d", limits.Hard, limits.InodeHard)
	}
	other, err := os.Open(second)
	must(err)
	err = ioctl(int(other.Fd()), fsGetXAttr, &attrs2)
	other.Close()
	must(err)
	must(Remove(second+"/", func() error { return os.Remove(second) }))
	err = quota(int(f.Fd()), getQuota, uintptr(attrs2.Project), unsafe.Pointer(&released))
	if !errors.Is(err, unix.ENOENT) && (err != nil || released.Hard != 0 || released.InodeHard != 0) {
		t.Fatalf("quota retained: %+v %v", released, err)
	}
	second = project()
	if err = unix.Fallocate(int(f.Fd()), 0, 0, 1100<<20); !errors.Is(err, unix.EDQUOT) && !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("allocation beyond 1 GiB: %v", err)
	}
	must(os.WriteFile(filepath.Join(second, "workspace-data"), []byte("independent"), 0600))
}
