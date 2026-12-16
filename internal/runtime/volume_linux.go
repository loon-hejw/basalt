package runtime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hejw/basalt/internal/state"
	"github.com/hejw/basalt/internal/volume"
	"golang.org/x/sys/unix"
)

// The same store lock covers mount preparation through publishing the Running
// record. Older containers are checked by their recorded physical source.
func MigrateVolume(ctx context.Context, root, name string, nobody bool) error {
	if os.Geteuid() != 0 {
		return errors.New("volume migration requires root")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	vs := volume.NewStore(abs)
	if !volume.ValidName(name) {
		return errors.New("invalid volume name")
	}
	lock, err := vs.Lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unusedVolume(ctx, vs, name); err != nil {
		return err
	}
	backing, err := reserveIDs(volumeReservation)
	if err != nil {
		return err
	}
	return vs.Migrate(ctx, name, backing.UID, backing.GID, nobody)
}

func RemoveVolume(ctx context.Context, root, name string) error {
	abs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	vs := volume.NewStore(abs)
	return vs.Remove(name, func() error { return unusedVolume(ctx, vs, name) })
}

func unusedVolume(ctx context.Context, vs *volume.Store, name string) error {
	root := vs.Root
	st := state.NewStore(root)
	entries, err := os.ReadDir(filepath.Join(root, "containers"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	legacy := filepath.Join(root, "volumes", name)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		c, err := st.Load(entry.Name())
		if err != nil {
			return fmt.Errorf("cannot verify container %s: %w", entry.Name(), err)
		}
		if err = state.Refresh(c); err != nil {
			return err
		}
		if c.Status != state.StatusRunning {
			continue
		}
		for _, m := range c.Mounts {
			source, err := filepath.Abs(m.Source)
			if err != nil {
				return err
			}
			if source == legacy || source == vs.Path(name) || source == filepath.Join(vs.Path(name), "data") {
				return fmt.Errorf("volume in use by container %s", c.ID)
			}
		}
	}
	for _, source := range []string{legacy, vs.Path(name)} {
		if _, err := os.Lstat(source); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if rootlessService() {
			continue
		} // Other users' mount tables are private. Running attachments were checked under the store lock.
		if err := checkVolumeMounts(ctx, source); err != nil {
			return err
		}
	}
	return nil
}

// Compare filesystem-relative mount roots, including mounts held in another
// container's namespace or attached via an alternate state directory.
func checkVolumeMounts(ctx context.Context, path string) error {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &st); err != nil {
		return err
	}
	dev := fmt.Sprintf("%d:%d", st.Dev_major, st.Dev_minor)
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	var root string
	for line := range strings.SplitSeq(string(mounts), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[0] != strconv.FormatUint(st.Mnt_id, 10) {
			continue
		}
		rel, e := filepath.Rel(unescape.Replace(fields[4]), real)
		if e != nil {
			return e
		}
		root = filepath.Join(unescape.Replace(fields[3]), rel)
		break
	}
	if root == "" {
		return errors.New("could not identify volume filesystem")
	}
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, d := range procs {
		if _, e := strconv.Atoi(d.Name()); e != nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		dir := filepath.Join("/proc", d.Name())
		ns, e := os.Readlink(filepath.Join(dir, "ns", "mnt"))
		if errors.Is(e, os.ErrNotExist) || errors.Is(e, unix.ESRCH) {
			continue
		}
		if e != nil {
			return e
		}
		if seen[ns] {
			continue
		}
		f, e := os.Open(filepath.Join(dir, "mountinfo"))
		if errors.Is(e, os.ErrNotExist) || errors.Is(e, unix.ESRCH) {
			continue
		}
		if e != nil {
			return e
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 4096), 1<<20)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 6 || fields[2] != dev {
				continue
			}
			target := unescape.Replace(fields[3])
			if target == root || strings.HasPrefix(target, root+"/") {
				f.Close()
				return fmt.Errorf("volume still mounted in %s", ns)
			}
		}
		e = errors.Join(sc.Err(), f.Close())
		if errors.Is(e, unix.ESRCH) || errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return e
		}
		seen[ns] = true
	}
	return nil
}
