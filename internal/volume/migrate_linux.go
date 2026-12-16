package volume

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/core/userns"
	"golang.org/x/sys/unix"
)

type migrationSource struct {
	Device, Inode uint64
	Backup        string
}

// Migrate is called under the store lock, after the runtime checks for live mounts.
func (s *Store) Migrate(ctx context.Context, name string, uid, gid int, nobody bool) error {
	if !validName.MatchString(name) || uid < 65536 || gid < 65536 {
		return errors.New("invalid migration name or backing owners")
	}
	old := s.legacy(name)
	source, err := unix.Open(old, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		var m migrationSource
		return storage.ReadJSON(filepath.Join(s.Path(name), "migration.json"), &m)
	}
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(source), old)
	defer dir.Close()
	var st unix.Stat_t
	if err = unix.Fstat(source, &st); err != nil {
		return err
	}
	if (st.Uid == 65534 || st.Gid == 65534) && !nobody {
		return fmt.Errorf("%s has ambiguous legacy owner %d:%d; confirm with --legacy-nobody", old, st.Uid, st.Gid)
	}
	q := filepath.Join(s.volumesDir(), ".retired")
	if err = storage.PrivateDirectory(q); err != nil {
		return err
	}
	dest := s.Path(name)
	origin := migrationSource{uint64(st.Dev), st.Ino, name + "-" + rand.Text()}
	if present, err := directory(dest); err != nil {
		return err
	} else if present {
		if err = storage.ReadJSON(filepath.Join(dest, "migration.json"), &origin); err != nil {
			return err
		}
		if origin.Device != uint64(st.Dev) || origin.Inode != st.Ino || !validName.MatchString(origin.Backup) {
			return errors.New("migration source changed")
		}
	} else {
		tmp := filepath.Join(filepath.Dir(dest), ".migrate-"+name)
		if err = os.RemoveAll(tmp); err != nil {
			return err
		}
		if err = os.Mkdir(tmp, 0700); err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		data := filepath.Join(tmp, "data")
		if err = os.Mkdir(data, 0700); err != nil {
			return err
		}
		c := volumeCopy{ctx, uid, gid, nobody, uint64(st.Dev), map[[2]uint64]string{}}
		if err = c.copyDir(dir, data, st); err != nil {
			return err
		}
		if err = storage.WriteJSON(filepath.Join(tmp, "owners.json"), ownership{"restricted", uid, gid}, 0700, 0600); err != nil {
			return err
		}
		if err = storage.WriteJSON(filepath.Join(tmp, "migration.json"), origin, 0700, 0600); err != nil {
			return err
		}
		if err = os.Rename(tmp, dest); err != nil {
			return err
		}
	}
	if err = syncDirectory(filepath.Dir(dest)); err != nil {
		return err
	}
	if err = os.Rename(old, filepath.Join(q, origin.Backup)); err != nil {
		return err
	}
	return errors.Join(syncDirectory(q), syncDirectory(s.volumesDir()))
}

func syncDirectory(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

type volumeCopy struct {
	ctx      context.Context
	uid, gid int
	nobody   bool
	dev      uint64
	links    map[[2]uint64]string
}

func (c *volumeCopy) owners(path string, st unix.Stat_t) error {
	u, g := int(st.Uid), int(st.Gid)
	if !c.nobody && (u == 65534 || g == 65534) {
		return fmt.Errorf("ambiguous legacy owner %d:%d on %s; confirm with --legacy-nobody", u, g, path)
	}
	if c.nobody {
		if u == 65534 {
			u = 0
		}
		if g == 65534 {
			g = 0
		}
	}
	if u >= userns.ImageCount || g >= userns.ImageCount {
		return fmt.Errorf("cannot translate owner %d:%d on %s", u, g, path)
	}
	return os.Lchown(path, c.uid+u, c.gid+g)
}

func (c *volumeCopy) copyDir(dir *os.File, to string, st unix.Stat_t) error {
	for {
		names, err := dir.Readdirnames(128)
		for _, name := range names {
			if err := c.ctx.Err(); err != nil {
				return err
			}
			if err := c.copyEntry(dir, name, filepath.Join(to, name)); err != nil {
				return fmt.Errorf("migrate %s: %w", name, err)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	if err := c.owners(to, st); err != nil {
		return err
	}
	mode := os.FileMode(st.Mode & 0777)
	if st.Mode&unix.S_ISVTX != 0 {
		mode |= os.ModeSticky
	}
	if err := os.Chmod(to, mode); err != nil {
		return err
	}
	return syncDirectory(to)
}

func (c *volumeCopy) copyEntry(parent *os.File, name, to string) error {
	pfd := int(parent.Fd())
	var st unix.Stat_t
	if err := unix.Fstatat(pfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if uint64(st.Dev) != c.dev {
		return errors.New("volume contains a nested filesystem")
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		link, err := os.Readlink(filepath.Join(fmt.Sprintf("/proc/self/fd/%d", pfd), name))
		if err != nil {
			return err
		}
		if err = os.Symlink(link, to); err != nil {
			return err
		}
		return c.owners(to, st)
	}
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOFOLLOW
	kind := st.Mode & unix.S_IFMT
	if kind == unix.S_IFDIR {
		flags |= unix.O_DIRECTORY
	} else if kind != unix.S_IFREG {
		return errors.New("unsupported special file")
	}
	fd, err := unix.Openat2(pfd, name, &unix.OpenHow{Flags: uint64(flags), Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if err != nil {
		return err
	}
	in := os.NewFile(uintptr(fd), name)
	defer in.Close()
	var opened unix.Stat_t
	if err = unix.Fstat(fd, &opened); err != nil {
		return err
	}
	if st.Ino != opened.Ino || st.Dev != opened.Dev || st.Mode != opened.Mode {
		return errors.New("volume changed during migration")
	}
	if kind == unix.S_IFDIR {
		if err = os.Mkdir(to, 0700); err != nil {
			return err
		}
		return c.copyDir(in, to, st)
	}
	key := [2]uint64{uint64(st.Dev), st.Ino}
	if st.Nlink > 1 {
		if prior, ok := c.links[key]; ok {
			return os.Link(prior, to)
		}
		c.links[key] = to
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	before := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, before), in)
	if err != nil {
		return err
	}
	if n != st.Size {
		return errors.New("source size changed")
	}
	if _, err = out.Seek(0, 0); err != nil {
		return err
	}
	after := sha256.New()
	if _, err = io.Copy(after, out); err != nil {
		return err
	}
	if string(before.Sum(nil)) != string(after.Sum(nil)) {
		return errors.New("copy verification failed")
	}
	if err = c.owners(to, st); err != nil {
		return err
	}
	if err = out.Chmod(os.FileMode(st.Mode & 0777)); err != nil {
		return err
	}
	return out.Sync()
}
