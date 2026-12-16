package image

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/core/userns"
	"golang.org/x/sys/unix"
)

type Member struct {
	Provider  int               `json:"-"`
	DevMajor  int64             `json:"dev_major,omitempty"`
	DevMinor  int64             `json:"dev_minor,omitempty"`
	Xattrs    map[string]string `json:"xattrs,omitempty"`
	Type      byte              `json:"type"`
	Mode      int64             `json:"mode"`
	UID       int               `json:"uid,omitempty"`
	GID       int               `json:"gid,omitempty"`
	Link      string            `json:"link,omitempty"`
	Size      int64             `json:"size,omitempty"`
	ModTime   time.Time         `json:"mtime"`
	Source    string            `json:"-"`
	layerRoot string
}

func (s *Store) memberPath(id string) string {
	return filepath.Join(s.Root, "layers", "metadata", layerHex(id)+".json")
}

func (s *Store) nativePath(id string) string {
	return filepath.Join(s.Root, "layers", "overlay-v1", layerHex(id))
}

func (s *Store) HasMetadata(id string) bool { _, err := os.Stat(s.memberPath(id)); return err == nil }

func (s *Store) IndexLayer(id string, r io.Reader) error { _, err := s.extractLayer(id, r); return err }

type View struct {
	Key      string
	Manifest ImageManifest
	Files    map[string]Member
	direct   bool
}

func (s *Store) layerMembers(id string) (map[string]Member, error) {
	if !digestPattern.MatchString(id) {
		return nil, fmt.Errorf("invalid layer digest %q", id)
	}
	members := map[string]Member{}
	err := storage.ReadJSON(s.memberPath(id), &members)
	if !errors.Is(err, fs.ErrNotExist) {
		return members, err
	}
	// Locally imported layers from older stores have only their on-disk metadata.
	root := s.LayerPath(id)
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		var link string
		if st.Mode()&os.ModeSymlink != 0 {
			link, err = os.Readlink(p)
			if err != nil {
				return err
			}
		}
		h, err := tar.FileInfoHeader(st, link)
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		members[name] = Member{Type: h.Typeflag, Mode: h.Mode, UID: h.Uid, GID: h.Gid, Size: h.Size, ModTime: h.ModTime, Link: link}
		return nil
	})
	return members, err
}

func (v *View) remove(path string, childrenOnly bool) {
	if path == "." && childrenOnly {
		clear(v.Files)
		return
	}
	if !childrenOnly {
		delete(v.Files, path)
	}
	for name := range v.Files {
		if strings.HasPrefix(name, path+"/") {
			delete(v.Files, name)
		}
	}
}

// imagePath resolves parent links in the virtual image namespace only.
func (v *View) imagePath(name string) (string, error) {
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("invalid image path %q", name)
	}
	var parents []string
	pending := strings.Split(filepath.Dir(name), "/")
	links := 0
	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(parents) == 0 {
				return "", fmt.Errorf("image path leaves root: %s", name)
			}
			parents = parents[:len(parents)-1]
			continue
		}
		parent := strings.Join(append(parents, part), "/")
		e, exists := v.Files[parent]
		if exists && e.Type == tar.TypeSymlink {
			links++
			if links > 40 || e.Link == "" {
				return "", fmt.Errorf("invalid image link at %s", parent)
			}
			if filepath.IsAbs(e.Link) {
				parents = nil
			}
			pending = append(strings.Split(e.Link, "/"), pending...)
			continue
		}
		if exists && e.Type != tar.TypeDir {
			return "", fmt.Errorf("non-directory image parent %s", parent)
		}
		parents = append(parents, part)
	}
	return filepath.Join(strings.Join(parents, "/"), filepath.Base(name)), nil
}

func viewKey(m ImageManifest) (string, error) {
	// Tags and pull timestamps do not participate in the content identity.
	target := m.Platform
	if target == "" || target == "local" {
		target = "linux/" + runtime.GOARCH
	}
	raw, err := json.Marshal([]any{"rootfs-v3", m.ManifestDigest, target, m.Layers, m.Env, m.WorkingDir, m.Entrypoint, m.Cmd})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

func (s *Store) View(ctx context.Context, m ImageManifest) (*View, error) {
	if len(m.Layers) == 0 {
		return nil, errors.New("image has no filesystem layers")
	}
	key, err := viewKey(m)
	if err != nil {
		return nil, err
	}
	v := &View{Key: key, Manifest: m, Files: map[string]Member{}, direct: true}
	for _, id := range m.Layers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		members, err := s.Layer(id).Entries()
		if err != nil {
			return nil, err
		}
		if err := v.applyLayer(s.LayerPath(id), members); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func (v *View) applyLayer(root string, members map[string]Member) error {
	var names, whiteouts []string
	for name := range members {
		if !filepath.IsLocal(name) {
			return fmt.Errorf("invalid layer member %q", name)
		}
		if strings.HasPrefix(filepath.Base(name), ".wh.") {
			dest, err := v.imagePath(name)
			if err != nil {
				return err
			}
			if dest != name || name == ".wh..wh..opq" {
				v.direct = false
			}
			whiteouts = append(whiteouts, dest)
		} else if name != "." {
			names = append(names, name)
		}
		// OverlayFS takes directory attributes from the highest physical
		// directory. An implicit tar parent instead inherits the previous
		// layer's attributes (and may even resolve through a symlink).
		for p := filepath.Dir(name); p != "." && v.direct; p = filepath.Dir(p) {
			if _, explicit := members[p]; explicit {
				break
			}
			prior, exists := v.Files[p]
			if exists && (prior.Type != tar.TypeDir || prior.Mode != 0755 || prior.UID != 0 || prior.GID != 0 || !prior.ModTime.IsZero()) {
				v.direct = false
			}
			if !exists && strings.HasPrefix(filepath.Base(name), ".wh.") {
				v.direct = false
			}
		}
	}
	for _, marker := range whiteouts {
		dir, base := filepath.Dir(marker), filepath.Base(marker)
		if base == ".wh..wh..opq" {
			v.remove(dir, true)
		} else {
			v.remove(filepath.Join(dir, strings.TrimPrefix(base, ".wh.")), false)
		}
	}
	sort.Strings(names)
	var hardlinks []string
	for _, rawName := range names {
		name, err := v.imagePath(rawName)
		if err != nil {
			return err
		}
		if name != rawName {
			v.direct = false
		}
		entry := members[rawName]
		if prior, ok := v.Files[name]; ok && prior.Type == tar.TypeDir && entry.Type != tar.TypeDir {
			v.remove(name, false)
		}
		switch entry.Type {
		case tar.TypeDir, tar.TypeSymlink:
		case tar.TypeLink:
			hardlinks = append(hardlinks, name)
		case tar.TypeReg, tar.TypeRegA:
			entry.Type = tar.TypeReg
			entry.layerRoot = root
			entry.Source = filepath.Join(entry.layerRoot, rawName)
		default:
			continue
		}
		// Tar entries may omit their parent directory headers. Record them in
		// this layer so that a later replacement can remove the entire subtree.
		for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
			if _, exists := v.Files[parent]; exists {
				break
			}
			v.Files[parent] = Member{Type: tar.TypeDir, Mode: 0755}
		}
		v.Files[name] = entry
	}
	for _, name := range hardlinks {
		e := v.Files[name]
		if e.Type != tar.TypeLink {
			continue
		}
		seen := map[string]bool{name: true}
		for e.Type == tar.TypeLink {
			dest, err := v.imagePath(e.Link)
			if err != nil || seen[dest] {
				return fmt.Errorf("invalid image hardlink %s", name)
			}
			seen[dest] = true
			var ok bool
			e, ok = v.Files[dest]
			if !ok {
				return fmt.Errorf("missing hardlink target for %s", name)
			}
		}
		if e.Type != tar.TypeReg && e.Type != tar.TypeRegA {
			return fmt.Errorf("invalid hardlink target for %s", name)
		}
		v.Files[name] = e
	}
	return nil
}

func (v *View) Names() []string {
	names := make([]string, 0, len(v.Files))
	for name := range v.Files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// MaterializeRoot publishes an immutable lower directory for OverlayFS. The ext4
// builder reads the same view's original numeric owners and modes from the layer headers.
func (s *Store) MaterializeRoot(ctx context.Context, v *View) (string, error) {
	return s.materialize(ctx, v, "", nil, nil)
}

func (s *Store) MaterializeSandboxRoot(ctx context.Context, v *View) (string, error) {
	return s.materialize(ctx, v, "/sandbox-ids-v1", userns.HostOwner, userns.HostOwner)
}

// SandboxRoot selects the native layer stack when the actual mount succeeds.
// The rootfs-cache path supplies the same snapshot/cache identity across
// workers and points at a directory for the single-lower fallback format.
func (s *Store) SandboxRoot(ctx context.Context, v *View, writable bool) (string, []string, error) {
	lowers, err := s.sandboxLowers(ctx, v, writable)
	if err != nil {
		return "", nil, err
	}
	if len(lowers) > 0 {
		var variant string
		if writable {
			variant = "/sandbox-ids-v1"
		}
		return s.viewPath(v.Key, variant), lowers, nil
	}
	materialize := s.MaterializeRoot
	if writable {
		materialize = s.MaterializeSandboxRoot
	}
	root, err := materialize(ctx, v)
	return root, nil, err
}

func (s *Store) MaterializeServiceRoot(ctx context.Context, v *View, uid, gid int) (string, error) {
	owner := func(base int) func(int, int) (int, error) {
		return func(id, _ int) (int, error) {
			if id < 0 || id >= userns.ImageCount {
				return 0, fmt.Errorf("unmapped image owner %d", id)
			}
			return base + id, nil
		}
	}
	return s.materialize(ctx, v, fmt.Sprintf("/service-v2/%d/%d", uid, gid), owner(uid), owner(gid))
}

// MaterializeSingleID is used when the invoking user has no subordinate IDs.
func (s *Store) MaterializeSingleID(ctx context.Context, v *View) (string, error) {
	flatten := func(int, int) (int, error) { return 0, nil }
	return s.materialize(ctx, v, "/rootless-single-id", flatten, flatten)
}

func (s *Store) viewPath(key, variant string) string {
	if variant != "" {
		key = fmt.Sprintf("%x", sha256.Sum256([]byte(key+variant)))
	}
	return filepath.Join(s.Root, "rootfs-cache", key)
}

func (s *Store) materialize(ctx context.Context, v *View, variant string, owner, group func(int, int) (int, error)) (string, error) {
	dest := s.viewPath(v.Key, variant)
	base, key := filepath.Dir(dest), filepath.Base(dest)
	lock, err := storage.Lock(filepath.Join(base, key+".lock"), false, 0700)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if st, err := os.Stat(dest); err == nil && st.IsDir() {
		return dest, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	tmp, err := os.MkdirTemp(base, ".build-")
	if err != nil {
		return "", err
	}
	defer filetree.RemoveTree(tmp)
	if err := v.writeTree(ctx, tmp, owner, group, copyRegular, nil); err != nil {
		return "", err
	}
	return dest, os.Rename(tmp, dest)
}

// writeTree installs the final directory attributes after publishing all children.
func (v *View) writeTree(ctx context.Context, tmp string, owner, group func(int, int) (int, error), payload func(Member, string) error, markers func() error) error {
	var err error
	names := v.Names()
	links := map[string]string{}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := v.Files[name]
		path := filepath.Join(tmp, name)
		switch e.Type {
		case tar.TypeDir:
			err = os.Mkdir(path, 0700)
		case tar.TypeSymlink:
			err = os.Symlink(e.Link, path)
		default:
			if first, ok := links[e.Source]; ok {
				err = os.Link(first, path)
			} else {
				err = payload(e, path)
				links[e.Source] = path
			}
		}
		if err != nil {
			return err
		}
	}
	if markers != nil {
		if err = markers(); err != nil {
			return err
		}
	}
	// Apply directory modes after writing children. A cached image never needs
	// host set-id executables; the guest receives the original mode via its tar header.
	for i := len(names) - 1; i >= 0; i-- {
		name := names[i]
		e := v.Files[name]
		path := filepath.Join(tmp, name)
		if os.Geteuid() == 0 {
			uid, gid := e.UID, e.GID
			if owner != nil {
				uid, err = owner(uid, os.Geteuid())
				if err != nil {
					return err
				}
				gid, err = group(gid, os.Getegid())
				if err != nil {
					return err
				}
			}
			if err = os.Lchown(path, uid, gid); err != nil {
				return err
			}
		}
		if e.Type != tar.TypeSymlink {
			perm := fs.FileMode(e.Mode & 0777)
			if e.Mode&01000 != 0 {
				perm |= os.ModeSticky
			}
			if err = os.Chmod(path, perm); err != nil {
				return err
			}
			if !e.ModTime.IsZero() {
				if err = os.Chtimes(path, e.ModTime, e.ModTime); err != nil {
					return err
				}
			}
		}
	}
	if owner != nil && os.Geteuid() == 0 {
		rootUID, _ := owner(0, os.Geteuid())
		rootGID, _ := group(0, os.Getegid())
		if err = os.Chown(tmp, rootUID, rootGID); err != nil {
			return err
		}
	}
	if err = os.Chmod(tmp, 0755); err != nil {
		return err
	}
	return nil
}

// OpenRegular opens a layer payload beneath its verified layer root.
func (m Member) OpenRegular() (*os.File, error) {
	rel, err := filepath.Rel(m.layerRoot, m.Source)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("invalid layer source %s", m.Source)
	}
	root, err := os.OpenRoot(m.layerRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	parent, err := root.Open(filepath.Dir(rel))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	// os.Root resolves symlinks within its root. Pin the parent and let the
	// kernel enforce O_NOFOLLOW specifically on the payload's final component.
	fd, err := unix.Openat(int(parent.Fd()), filepath.Base(rel), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), m.Source)
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("invalid layer file %s", m.Source)
	}
	return f, nil
}

func copyRegular(member Member, dest string) error {
	f, err := member.OpenRegular()
	if err != nil {
		return err
	}
	defer f.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, f)
	return errors.Join(err, out.Close())
}
