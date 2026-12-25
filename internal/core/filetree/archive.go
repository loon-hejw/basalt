package filetree

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	MaxArchiveEntries         = 100_000
	DefaultArchiveBytes int64 = 1 << 30
)

var ErrArchiveLimit = errors.New("workspace exceeds disk allowance")

// ArchiveUsage bounds snapshot bytes (wire or expanded, whichever is larger)
// and distinct filesystem entries, including implicit parent directories.
type ArchiveUsage struct{ Bytes, Paths int64 }

func Pack(output io.Writer, dir, identity string) error {
	return pack(output, dir, identity, nil, "", false, 0)
}

func PackWithComment(output io.Writer, dir, identity, comment string) error {
	return pack(output, dir, identity, nil, comment, false, 0)
}

// PackLimited caps the wire data, expanded tar and entry count during export.
func PackLimited(out io.Writer, dir, identity string, skip func(string) bool, limit int64) error {
	if limit <= 0 {
		return ErrArchiveLimit
	}
	return pack(out, dir, identity, skip, "", false, limit)
}

func Unpack(input io.Reader, dir, identity string) error {
	return UnpackLimited(input, dir, identity, 0)
}

// UnpackLimited counts both the compressed stream and expanded tar (including headers).
func UnpackLimited(input io.Reader, dir, identity string, limit int64) error {
	return unpack(input, dir, identity, limit, nil, false)
}

func UnpackWithComment(input io.Reader, dir, identity string) (string, error) {
	var comment string
	return comment, unpack(input, dir, identity, 0, &comment, false)
}

func LimitArchiveReader(r io.Reader, limit int64) io.Reader { return &archiveBudget{r, max(0, limit)} }

func CopyLimited(dst io.Writer, src io.Reader, limit int64) error {
	if limit <= 0 {
		return ErrArchiveLimit
	}
	_, err := io.Copy(dst, LimitArchiveReader(src, limit))
	return err
}

func limitReader(r io.Reader, limit int64) io.Reader {
	if limit > 0 {
		return &archiveBudget{r, limit}
	}
	return r
}

func limitWriter(w io.Writer, limit int64) io.Writer {
	if limit > 0 {
		return &budgetWriter{w, limit}
	}
	return w
}

func trackPaths(paths map[string]struct{}, name string) error {
	for p := name; p != "."; p = path.Dir(p) {
		if _, ok := paths[p]; ok {
			return nil
		}
		if len(paths) >= MaxArchiveEntries {
			return ErrArchiveLimit
		}
		paths[p] = struct{}{}
	}
	return nil
}

func MeasureArchive(r io.Reader) (ArchiveUsage, error) {
	var usage ArchiveUsage
	wire := &archiveBudget{r, DefaultArchiveBytes}
	gz, err := gzip.NewReader(wire)
	if err != nil {
		return usage, err
	}
	defer gz.Close()
	expanded := &archiveBudget{gz, DefaultArchiveBytes}
	tr := tar.NewReader(expanded)
	paths := map[string]struct{}{}
	var entries, logical int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return usage, err
		}
		entries++
		if entries > MaxArchiveEntries+1 || h.Size > DefaultArchiveBytes-logical {
			return usage, ErrArchiveLimit
		}
		logical += h.Size
		if entries == 1 && h.Name == "runtime" {
			continue
		}
		name, ok := strings.CutPrefix(h.Name, "workspace/")
		if !ok || !fs.ValidPath(name) || len(name) > 4095 {
			return usage, ErrArchiveLimit
		}
		if err := trackPaths(paths, name); err != nil {
			return usage, err
		}
	}
	if _, err = io.Copy(io.Discard, expanded); err != nil {
		return usage, err
	}
	usage.Bytes = max(DefaultArchiveBytes-wire.left, DefaultArchiveBytes-expanded.left, logical)
	usage.Paths = int64(len(paths))
	return usage, nil
}

func pack(output io.Writer, dir, identity string, skip func(string) bool, comment string, private bool, limit int64) error {
	gz := gzip.NewWriter(limitWriter(output, limit))
	gz.Comment = comment
	tw := tar.NewWriter(limitWriter(gz, limit))
	if err := tw.WriteHeader(&tar.Header{Name: "runtime", Mode: 0600, Size: int64(len(identity))}); err != nil {
		return err
	}
	if _, err := io.WriteString(tw, identity); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	links, count := map[string]string{}, 0
	source := root.FS()
	if limit > 0 {
		source = &archiveFS{FS: source, remaining: MaxArchiveEntries}
	}
	err = fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if skip != nil && skip(name) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if count++; limit > 0 && count > MaxArchiveEntries {
			return ErrArchiveLimit
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		upper := private && (name == "upper" || strings.HasPrefix(name, "upper/"))
		var link string
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			if link, err = root.Readlink(name); err != nil {
				return err
			}
			if !upper && !localLink(name, link) {
				return fmt.Errorf("workspace link leaves the workspace: %s", name)
			}
		case !info.IsDir() && !info.Mode().IsRegular() && !(upper && info.Mode()&os.ModeCharDevice != 0):
			return fmt.Errorf("cannot snapshot special file %s", name)
		}
		header, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		header.Name = "workspace/" + name
		if upper {
			if inode := upperInode(info); inode != "" {
				if target := links[inode]; target != "" {
					header.Typeflag, header.Linkname, header.Size = tar.TypeLink, target, 0
				} else {
					links[inode] = header.Name
				}
			}
			if err := setUpperHeader(filepath.Join(dir, name), header); err != nil {
				return err
			}
		}
		if err = tw.WriteHeader(header); err != nil {
			return err
		}
		if !info.Mode().IsRegular() || header.Typeflag == tar.TypeLink {
			return nil
		}
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, f)
		return errors.Join(err, f.Close())
	})
	return errors.Join(err, tw.Close(), gz.Close())
}

// fs.WalkDir normally reads an entire directory before invoking its callback.
type archiveFS struct {
	fs.FS
	remaining int
}

func (a *archiveFS) ReadDir(name string) ([]fs.DirEntry, error) {
	f, err := a.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d, ok := f.(fs.ReadDirFile)
	if !ok {
		return nil, errors.New("cannot read archive directory")
	}
	var entries []fs.DirEntry
	for {
		batch, err := d.ReadDir(128)
		if len(batch) > a.remaining {
			return nil, ErrArchiveLimit
		}
		a.remaining -= len(batch)
		entries = append(entries, batch...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

func localLink(name, target string) bool {
	return target != "" && !path.IsAbs(target) && filepath.IsLocal(path.Join(path.Dir(name), target))
}

type dirMeta struct {
	name  string
	mode  fs.FileMode
	mtime time.Time
}

func unpack(input io.Reader, dir, identity string, limit int64, comment *string, private bool) error {
	gz, err := gzip.NewReader(limitReader(input, limit))
	if err != nil {
		return err
	}
	defer gz.Close()
	if comment != nil {
		*comment = gz.Comment
	}
	expanded := limitReader(gz, limit)
	tr := tar.NewReader(expanded)
	h, err := tr.Next()
	if err != nil {
		return err
	}
	if h.Name != "runtime" || h.Typeflag != tar.TypeReg || h.Size != int64(len(identity)) {
		return errors.New("invalid snapshot identity")
	}
	marker, err := io.ReadAll(tr)
	if err != nil {
		return err
	}
	if string(marker) != identity {
		return errors.New("snapshot task or runtime version mismatch")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	var dirs []dirMeta
	remainingFiles, entries, paths := limit, 0, map[string]struct{}{}
	for {
		if h, err = tr.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		name, ok := strings.CutPrefix(h.Name, "workspace/")
		if !ok || name == "." || !fs.ValidPath(name) {
			return fmt.Errorf("invalid snapshot path %q", h.Name)
		}
		if limit > 0 {
			if entries++; entries > MaxArchiveEntries || len(name) > 4095 {
				return ErrArchiveLimit
			}
			if err := trackPaths(paths, name); err != nil {
				return err
			}
		}
		upper := private && (name == "upper" || strings.HasPrefix(name, "upper/"))
		if upper {
			if name == "upper" && h.Typeflag != tar.TypeDir {
				return errors.New("private image upper must be a directory")
			}
			if err := checkUpperParents(root, name); err != nil {
				return err
			}
		}
		if err = root.MkdirAll(path.Dir(name), 0700); err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err = root.MkdirAll(name, 0700); err != nil {
				return err
			}
			mode := fs.FileMode(h.Mode).Perm()
			if upper && h.Mode&01000 != 0 {
				mode |= os.ModeSticky
			}
			dirs = append(dirs, dirMeta{name, mode, h.ModTime})
		case tar.TypeSymlink:
			if !upper && !localLink(name, h.Linkname) {
				return fmt.Errorf("invalid snapshot link %s", name)
			}
			if err = root.Symlink(h.Linkname, name); err != nil {
				return err
			}
		case tar.TypeReg:
			if limit > 0 {
				if h.Size > remainingFiles {
					return ErrArchiveLimit
				}
				remainingFiles -= h.Size
			}
			f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if err == nil {
				err = f.Chmod(fs.FileMode(h.Mode).Perm())
			}
			if err = errors.Join(err, f.Close()); err != nil {
				return err
			}
			if err = root.Chtimes(name, h.ModTime, h.ModTime); err != nil {
				return err
			}
		case tar.TypeLink:
			target, ok := strings.CutPrefix(h.Linkname, "workspace/")
			if !upper || !ok || !fs.ValidPath(target) || !strings.HasPrefix(target, "upper/") {
				return fmt.Errorf("invalid private hard link %q", h.Linkname)
			}
			if err := checkUpperParents(root, target); err != nil {
				return err
			}
			if st, err := root.Lstat(target); err != nil {
				return err
			} else if !st.Mode().IsRegular() {
				return errors.New("private hard link requires a regular target")
			}
			if err = root.Link(target, name); err != nil {
				return err
			}
		case tar.TypeChar:
			if !upper || h.Devmajor != 0 || h.Devminor != 0 {
				return fmt.Errorf("unsupported device in snapshot: %s", name)
			}
			if err := makeWhiteout(filepath.Join(dir, name)); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported snapshot entry %s", name)
		}
		if upper {
			if err := restoreUpperHeader(filepath.Join(dir, name), h); err != nil {
				return err
			}
		}
	}
	if _, err = io.Copy(io.Discard, expanded); err != nil {
		return err
	}
	for _, d := range slices.Backward(dirs) {
		if err = errors.Join(root.Chtimes(d.name, d.mtime, d.mtime), root.Chmod(d.name, d.mode)); err != nil {
			return err
		}
	}
	return nil
}

type budgetWriter struct {
	w    io.Writer
	left int64
}

func (b *budgetWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > b.left {
		return 0, ErrArchiveLimit
	}
	n, err := b.w.Write(p)
	b.left -= int64(n)
	return n, err
}

type archiveBudget struct {
	r    io.Reader
	left int64
}

func (b *archiveBudget) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.left == 0 {
		var one [1]byte
		if n, err := b.r.Read(one[:]); n > 0 {
			return 0, ErrArchiveLimit
		} else {
			return 0, err
		}
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.r.Read(p)
	b.left -= int64(n)
	return n, err
}

func PackPrivate(w io.Writer, dir, identity, comment string) error {
	return pack(w, dir, identity, func(name string) bool { return name == "tmp" || name == "work" }, comment, true, 0)
}

func UnpackPrivate(r io.Reader, dir, identity string) (string, error) {
	var comment string
	if err := unpack(r, dir, identity, 0, &comment, true); err != nil {
		return "", err
	}
	for _, n := range []string{"tmp", "work"} {
		if err := os.Mkdir(filepath.Join(dir, n), 0700); err != nil {
			return "", err
		}
	}
	return comment, nil
}

func ClonePrivate(source, dest string) error {
	rd, wr := io.Pipe()
	go func() { wr.CloseWithError(PackPrivate(wr, source, "fork-oci-v1", "")) }()
	_, err := UnpackPrivate(rd, dest, "fork-oci-v1")
	rd.CloseWithError(err)
	return err
}

func checkUpperParents(root *os.Root, name string) error {
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		if st, err := root.Lstat(dir); err != nil {
			return err
		} else if !st.IsDir() {
			return fmt.Errorf("invalid private snapshot directory %s", dir)
		}
	}
	return nil
}
