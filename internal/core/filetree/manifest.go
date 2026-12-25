package filetree

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"
)

type Manifest []ManifestEntry

type ManifestEntry struct {
	Path    string      `json:"path"`
	Kind    string      `json:"kind"`
	Mode    fs.FileMode `json:"mode"`
	ModTime time.Time   `json:"mtime"`
	Size    int64       `json:"size,omitempty"`
	Digest  string      `json:"sha256,omitempty"`
	Target  string      `json:"target,omitempty"`
}

func DigestValid(d string) bool {
	if len(d) != 2*sha256.Size {
		return false
	}
	for _, c := range d {
		if !(c >= 'a' && c <= 'f' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func HashRegular(root *os.Root, name string) (digest [sha256.Size]byte, size int64, err error) {
	f, err := root.Open(name)
	if err != nil {
		return digest, 0, err
	}
	h := sha256.New()
	size, err = io.Copy(h, f)
	err = errors.Join(err, f.Close())
	copy(digest[:], h.Sum(nil))
	return digest, size, err
}

func ScanManifest(root *os.Root) (Manifest, error) {
	m := Manifest{}
	err := fs.WalkDir(&archiveFS{FS: root.FS(), remaining: MaxArchiveEntries}, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if len(m) >= MaxArchiveEntries || len(name) > 4095 {
			return ErrArchiveLimit
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		e := ManifestEntry{Path: name, Mode: st.Mode().Perm(), ModTime: st.ModTime().UTC()}
		switch {
		case d.IsDir():
			e.Kind = "dir"
		case d.Type()&fs.ModeSymlink != 0:
			e.Kind = "link"
			if e.Target, err = root.Readlink(name); err != nil {
				return err
			}
			if !localLink(name, e.Target) {
				return fmt.Errorf("link leaves the workspace: %s", name)
			}
		case st.Mode().IsRegular():
			e.Kind = "file"
			digest, size, err := HashRegular(root, name)
			if err != nil {
				return err
			}
			e.Size, e.Digest = size, hex.EncodeToString(digest[:])
		default:
			return fmt.Errorf("unsupported workspace entry %q", name)
		}
		m = append(m, e)
		return nil
	})
	return m, err
}

func (m Manifest) Validate(limit int64) error {
	if len(m) > MaxArchiveEntries {
		return ErrArchiveLimit
	}
	kinds, sizes, left := map[string]string{".": "dir"}, map[string]int64{}, limit
	for _, e := range m {
		if len(e.Path) > 4095 {
			return ErrArchiveLimit
		}
		if e.Path == "." || !fs.ValidPath(e.Path) || kinds[e.Path] != "" || kinds[path.Dir(e.Path)] != "dir" || e.Mode != e.Mode.Perm() {
			return fmt.Errorf("invalid manifest path or mode %q", e.Path)
		}
		kinds[e.Path] = e.Kind
		if e.Kind != "file" && (e.Digest != "" || e.Size != 0) || e.Kind != "link" && e.Target != "" {
			return errors.New("unexpected manifest metadata")
		}
		switch e.Kind {
		case "dir":
		case "link":
			if !localLink(e.Path, e.Target) {
				return fmt.Errorf("invalid manifest link %q", e.Path)
			}
		case "file":
			if !DigestValid(e.Digest) || e.Size < 0 {
				return errors.New("invalid manifest content")
			}
			if size, seen := sizes[e.Digest]; seen && size != e.Size {
				return errors.New("inconsistent blob size")
			}
			sizes[e.Digest] = e.Size
			if limit > 0 {
				if e.Size > left {
					return ErrArchiveLimit
				}
				left -= e.Size
			}
		default:
			return errors.New("invalid manifest entry kind")
		}
	}
	return nil
}

func (m Manifest) Files() map[string]ManifestEntry {
	out := make(map[string]ManifestEntry)
	for _, e := range m {
		if e.Kind == "file" {
			out[e.Digest] = e
		}
	}
	return out
}

type OpenBlob func(ManifestEntry) (io.ReadCloser, error)

func WorkspaceBlobs(root *os.Root) OpenBlob {
	return func(e ManifestEntry) (io.ReadCloser, error) { return root.Open(e.Path) }
}

func copyBlob(dst io.Writer, src io.Reader, e ManifestEntry) error {
	h := sha256.New()
	n, err := io.CopyN(io.MultiWriter(dst, h), src, e.Size)
	if err != nil {
		return err
	}
	var last [1]byte
	if extra, end := io.ReadFull(src, last[:]); extra != 0 || end != io.EOF || n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.Digest {
		return fmt.Errorf("workspace content changed or corrupt: %s", e.Path)
	}
	return nil
}

func InstallManifest(work string, m Manifest, limit int64, open OpenBlob) error {
	if err := m.Validate(limit); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(work), ".stage-delta-")
	if err != nil {
		return err
	}
	defer RemoveTree(tmp)
	root, err := os.OpenRoot(tmp)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, e := range m {
		switch e.Kind {
		case "dir":
			err = root.Mkdir(e.Path, 0700)
		case "link":
			err = root.Symlink(e.Target, e.Path)
		case "file":
			var src io.ReadCloser
			if src, err = open(e); err != nil {
				return err
			}
			var f *os.File
			if f, err = root.OpenFile(e.Path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); err == nil {
				if err = copyBlob(f, src, e); err == nil {
					err = f.Chmod(e.Mode)
				}
				err = errors.Join(err, f.Close())
			}
			if err = errors.Join(err, src.Close()); err == nil {
				err = root.Chtimes(e.Path, e.ModTime, e.ModTime)
			}
		}
		if err != nil {
			return err
		}
	}
	for _, e := range slices.Backward(m) {
		if e.Kind == "dir" {
			if err = errors.Join(root.Chtimes(e.Path, e.ModTime, e.ModTime), root.Chmod(e.Path, e.Mode)); err != nil {
				return err
			}
		}
	}
	return ExchangeDirs(tmp, work)
}

type BlobStore string

func (s BlobStore) Has(e ManifestEntry) (bool, error) {
	p := filepath.Join(string(s), e.Digest)
	st, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !st.Mode().IsRegular() || st.Size() != e.Size {
		return false, err
	}
	now := time.Now()
	return true, os.Chtimes(p, now, now)
}

func (s BlobStore) Open(e ManifestEntry) (io.ReadCloser, error) {
	p := filepath.Join(string(s), e.Digest)
	now := time.Now()
	if err := os.Chtimes(p, now, now); err != nil {
		return nil, err
	}
	return os.Open(p)
}

func (s BlobStore) Put(e ManifestEntry, src io.Reader) error {
	if !DigestValid(e.Digest) {
		return errors.New("invalid blob name")
	}
	if err := os.MkdirAll(string(s), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(string(s), ".blob-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = errors.Join(copyBlob(f, src, e), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(string(s), e.Digest))
}
