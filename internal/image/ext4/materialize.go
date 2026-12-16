// Package ext4 materializes an immutable OCI workload drive for Firecracker.
package ext4

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Microsoft/hcsshim/ext4/tar2ext4"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/rpc"
)

func Materialize(ctx context.Context, store *image.Store, m image.ImageManifest, bootVersion string, mountPoints ...string) (string, error) {
	// The caller holds the store layers lock through copying the resulting drive.
	view, err := store.View(ctx, m)
	if err != nil {
		return "", err
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte("guest-drive-v3/"+view.Key+"/"+bootVersion+"\x00"+strings.Join(mountPoints, "\x00"))))
	dir := filepath.Join(store.Root, "vm-images")
	path := filepath.Join(dir, view.Key+"."+key+".ext4")
	lock, err := storage.Lock(path+".lock", false, 0700)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if st, e := os.Stat(path); e == nil && st.Mode().IsRegular() {
		return path, nil
	} else if e != nil && !errors.Is(e, os.ErrNotExist) {
		return "", e
	}
	f, err := os.CreateTemp(dir, ".image-")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	r, w := io.Pipe()
	finished := make(chan error, 1)
	go func() { err := writeTar(ctx, w, view, mountPoints...); w.CloseWithError(err); finished <- err }()
	err = tar2ext4.ConvertTarToExt4(r, f)
	r.CloseWithError(err)
	if err = errors.Join(err, <-finished); err != nil {
		return "", err
	}
	if err = f.Chmod(0444); err == nil {
		err = f.Sync()
	}
	if err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	return path, os.Rename(f.Name(), path)
}

func writeTar(ctx context.Context, out io.Writer, v *image.View, mountPoints ...string) error {
	tw := tar.NewWriter(out)
	cfg := rpc.GuestImage{Env: v.Manifest.Env, WorkingDir: v.Manifest.WorkingDir, Args: append(append([]string{}, v.Manifest.Entrypoint...), v.Manifest.Cmd...)}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	if err = tw.WriteHeader(&tar.Header{Name: "config.json", Mode: 0400, Size: int64(len(data))}); err != nil {
		return err
	}
	if _, err = io.Copy(tw, bytes.NewReader(data)); err != nil {
		return err
	}
	if err = tw.WriteHeader(&tar.Header{Name: "rootfs", Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
		return err
	}
	// The trusted guest mounts only at physical directories. OCI files stay below rootfs/.
	dirs := []string{"workspace", "dev", "proc", "home", "home/sandbox", "tmp"}
	for _, target := range mountPoints {
		if !filepath.IsAbs(target) || filepath.Clean(target) != target || target == "/" {
			return errors.New("invalid workload mount point")
		}
		for p := strings.TrimPrefix(target, "/"); p != "."; p = filepath.Dir(p) {
			dirs = append(dirs, p)
		}
	}
	names := v.Names()
	slices.Sort(dirs)
	for _, p := range slices.Compact(dirs) {
		if e, ok := v.Files[p]; ok {
			if e.Type != tar.TypeDir {
				return fmt.Errorf("image mount point %s must be a directory", p)
			}
		} else {
			names = append(names, p)
		}
	}
	links := map[string]string{}
	slices.Sort(names)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		e, exists := v.Files[name]
		if !exists {
			e = image.Member{Type: tar.TypeDir, Mode: 0755}
		}
		h := &tar.Header{Name: "rootfs/" + name, Typeflag: e.Type, Mode: e.Mode, Uid: e.UID, Gid: e.GID, ModTime: e.ModTime, Linkname: e.Link, Format: tar.FormatPAX}
		if e.Type == tar.TypeReg {
			if prev, ok := links[e.Source]; ok {
				h.Typeflag = tar.TypeLink
				h.Linkname = prev
			} else {
				h.Size = e.Size
				h.Linkname = ""
				links[e.Source] = h.Name
			}
		}
		if strings.IndexByte(h.Name, 0) >= 0 {
			return errors.New("invalid image member name")
		}
		if err = tw.WriteHeader(h); err != nil {
			return err
		}
		if h.Typeflag == tar.TypeReg {
			f, err := e.OpenRegular()
			if err != nil {
				return err
			}
			_, e := io.CopyN(tw, f, h.Size)
			if err = errors.Join(e, f.Close()); err != nil {
				return err
			}
		}
	}
	return tw.Close()
}
