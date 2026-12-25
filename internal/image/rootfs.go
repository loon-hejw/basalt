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
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
func (s *Store) HasMetadata(id string) bool              { _, err := os.Stat(s.memberPath(id)); return err == nil }
func (s *Store) IndexLayer(id string, r io.Reader) error { _, err := s.extractLayer(id, r); return err }

type View struct {
	Key      string
	Manifest ImageManifest
	Files    map[string]Member
	direct   bool
}

func (s *Store) layerMembers(id string) (map[string]Member, error) {
	if !validDigest(id) {
		return nil, fmt.Errorf("invalid layer digest %q", id)
	}
	members := map[string]Member{}
	if err := storage.ReadJSON(s.memberPath(id), &members); !errors.Is(err, fs.ErrNotExist) {
		return members, err
	}
	root := s.LayerPath(id)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		var link string
		if st.Mode()&os.ModeSymlink != 0 {
			if link, err = os.Readlink(p); err != nil {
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

func (v *View) imagePath(name string) (string, error) {
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("invalid image path %q", name)
	}
	var parents []string
	pending, links := strings.Split(filepath.Dir(name), "/"), 0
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
		if e, exists := v.Files[parent]; exists && e.Type == tar.TypeSymlink {
			if links++; links > 40 || e.Link == "" {
				return "", fmt.Errorf("invalid image link at %s", parent)
			}
			if filepath.IsAbs(e.Link) {
				parents = nil
			}
			pending = append(strings.Split(e.Link, "/"), pending...)
			continue
		} else if exists && e.Type != tar.TypeDir {
			return "", fmt.Errorf("non-directory image parent %s", parent)
		}
		parents = append(parents, part)
	}
	return filepath.Join(strings.Join(parents, "/"), filepath.Base(name)), nil
}

func viewKey(m ImageManifest) (string, error) {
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
		isWh := strings.HasPrefix(filepath.Base(name), ".wh.")
		if isWh {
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
		for p := filepath.Dir(name); p != "." && v.direct; p = filepath.Dir(p) {
			if _, explicit := members[p]; explicit {
				break
			}
			prior, exists := v.Files[p]
			if exists && (prior.Type != tar.TypeDir || prior.Mode != 0755 || prior.UID != 0 || prior.GID != 0 || !prior.ModTime.IsZero()) || !exists && isWh {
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
	slices.Sort(names)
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
			entry.Type, entry.layerRoot, entry.Source = tar.TypeReg, root, filepath.Join(root, rawName)
		default:
			continue
		}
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
			if e, ok = v.Files[dest]; !ok {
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

func (v *View) Names() []string { return slices.Sorted(maps.Keys(v.Files)) }

func (s *Store) MaterializeRoot(ctx context.Context, v *View) (string, error) {
	return s.materialize(ctx, v, "", nil, nil)
}

func (s *Store) MaterializeSandboxRoot(ctx context.Context, v *View) (string, error) {
	return s.materialize(ctx, v, "/sandbox-ids-v1", userns.HostOwner, userns.HostOwner)
}

func (s *Store) SandboxRoot(ctx context.Context, v *View, writable bool) (string, []string, error) {
	lowers, err := s.sandboxLowers(ctx, v, writable)
	if err != nil {
		return "", nil, err
	}
	if len(lowers) > 0 {
		variant := ""
		if writable {
			variant = "/sandbox-ids-v1"
		}
		return s.viewPath(v.Key, variant), lowers, nil
	}
	if writable {
		root, err := s.MaterializeSandboxRoot(ctx, v)
		return root, nil, err
	}
	root, err := s.MaterializeRoot(ctx, v)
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

func (v *View) writeTree(ctx context.Context, tmp string, owner, group func(int, int) (int, error), payload func(Member, string) error, markers func() error) error {
	names, links := v.Names(), map[string]string{}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		e, path := v.Files[name], filepath.Join(tmp, name)
		var err error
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
		if err := markers(); err != nil {
			return err
		}
	}
	for _, name := range slices.Backward(names) {
		e, path := v.Files[name], filepath.Join(tmp, name)
		if os.Geteuid() == 0 {
			uid, gid := e.UID, e.GID
			var err error
			if owner != nil {
				if uid, err = owner(uid, os.Geteuid()); err == nil {
					gid, err = group(gid, os.Getegid())
				}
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
			if err := os.Chmod(path, perm); err != nil {
				return err
			}
			if !e.ModTime.IsZero() {
				if err := os.Chtimes(path, e.ModTime, e.ModTime); err != nil {
					return err
				}
			}
		}
	}
	if owner != nil && os.Geteuid() == 0 {
		rootUID, _ := owner(0, os.Geteuid())
		rootGID, _ := group(0, os.Getegid())
		if err := os.Chown(tmp, rootUID, rootGID); err != nil {
			return err
		}
	}
	return os.Chmod(tmp, 0755)
}

// WriteTar writes a tar entry (and payload if regular) to tw. If links is non-nil,
// duplicate regular-file sources are deduplicated as hard links.
func (m Member) WriteTar(tw *tar.Writer, name string, links map[string]string) error {
	if strings.IndexByte(name, 0) >= 0 {
		return errors.New("invalid image member name")
	}
	var pax map[string]string
	if len(m.Xattrs) > 0 {
		pax = make(map[string]string, len(m.Xattrs))
		for k, v := range m.Xattrs {
			pax["SCHILY.xattr."+k] = v
		}
	}
	h := &tar.Header{Name: name, Typeflag: m.Type, Mode: m.Mode, Uid: m.UID, Gid: m.GID, ModTime: m.ModTime, Linkname: m.Link, Size: m.Size, Devmajor: m.DevMajor, Devminor: m.DevMinor, PAXRecords: pax, Format: tar.FormatPAX}
	isReg := m.Type == tar.TypeReg || m.Type == tar.TypeRegA
	if isReg && links != nil {
		if prev, ok := links[m.Source]; ok {
			h.Typeflag, h.Linkname, h.Size = tar.TypeLink, prev, 0
			isReg = false
		} else {
			h.Linkname = ""
			links[m.Source] = name
		}
	}
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	if !isReg {
		return nil
	}
	f, err := m.OpenRegular()
	if err != nil {
		return err
	}
	_, err = io.CopyN(tw, f, h.Size)
	return errors.Join(err, f.Close())
}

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
	fd, err := unix.Openat(int(parent.Fd()), filepath.Base(rel), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), m.Source)
	if st, err := f.Stat(); err != nil {
		f.Close()
		return nil, err
	} else if !st.Mode().IsRegular() {
		f.Close()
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
