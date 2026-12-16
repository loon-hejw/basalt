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
	mount := os.Getenv("BASALT_TEST_XFS")
	if mount == "" {
		t.Skip("set BASALT_TEST_XFS to a scratch XFS mount with project quotas")
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(mount, &fs); err != nil {
		t.Fatal(err)
	}
	if fs.Bavail*uint64(fs.Bsize) < 1200<<20 {
		t.Fatal("fixture needs at least 1200 MiB free to distinguish the quota from a full filesystem")
	}
	project := func() string {
		t.Helper()
		dir, err := os.MkdirTemp(mount, "basalt-quota-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := Remove(dir, func() error { return os.RemoveAll(dir) }); err != nil {
				t.Error(err)
			}
		})
		if err = Assign(dir, 1); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	first, second := project(), project()
	f, err := os.Create(filepath.Join(first, "workspace-data"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var attrs attributes
	if err := ioctl(int(f.Fd()), fsGetXAttr, &attrs); err != nil {
		t.Fatal(err)
	}
	subdir := filepath.Join(first, "nested")
	if err := os.Mkdir(subdir, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(mount, filepath.Base(first)+"-link")
	if err := os.Symlink(subdir, link); err != nil {
		t.Fatal(err)
	}
	if err := Remove(link, func() error { return os.Remove(link) }); err != nil {
		t.Fatal(err)
	}
	if err := Remove(subdir+"/", func() error { return os.Remove(subdir) }); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("cleanup interrupted")
	if err := Remove(first, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	var limits diskQuota
	if err := quota(int(f.Fd()), getQuota, uintptr(attrs.Project), unsafe.Pointer(&limits)); err != nil {
		t.Fatal(err)
	}
	if limits.InodeHard != 65536 || limits.Hard != 1<<21 {
		t.Fatalf("unexpected XFS block/inode limits: %d/%d", limits.Hard, limits.InodeHard)
	}
	other, err := os.Open(second)
	if err != nil {
		t.Fatal(err)
	}
	var attrs2 attributes
	err = ioctl(int(other.Fd()), fsGetXAttr, &attrs2)
	other.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err = Remove(second+"/", func() error { return os.Remove(second) }); err != nil {
		t.Fatal(err)
	}
	var released diskQuota
	err = quota(int(f.Fd()), getQuota, uintptr(attrs2.Project), unsafe.Pointer(&released))
	if !errors.Is(err, unix.ENOENT) && (err != nil || released.Hard != 0 || released.InodeHard != 0) {
		t.Fatalf("quota retained: %+v %v", released, err)
	}
	second = project()
	err = unix.Fallocate(int(f.Fd()), 0, 0, 1100<<20)
	if !errors.Is(err, unix.EDQUOT) && !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("allocation beyond 1 GiB: %v", err)
	}
	if err = os.WriteFile(filepath.Join(second, "workspace-data"), []byte("independent"), 0600); err != nil {
		t.Fatal(err)
	}
}
