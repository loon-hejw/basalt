// Command lazy-pull compares eager ingestion and eStargz range reads using a
// cold private store and the same read-only filesystem and workload in both runs.
package main

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/registry/lazylayer"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
func check(err error) {
	if err != nil {
		panic(err)
	}
}

type fileNode struct {
	fs.Inode
	entry    image.Member
	provider image.LayerProvider
}

func (n *fileNode) Getattr(_ context.Context, _ fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	e := n.entry
	out.Mode, out.Size, out.Uid, out.Gid = uint32(e.Mode)&07777, uint64(e.Size), uint32(e.UID), uint32(e.GID)
	if !e.ModTime.IsZero() {
		out.SetTimes(nil, &e.ModTime, nil)
	}
	return 0
}
func (n *fileNode) Readlink(context.Context) ([]byte, syscall.Errno) { return []byte(n.entry.Link), 0 }
func (n *fileNode) Read(_ context.Context, _ fs.FileHandle, dst []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	f, err := n.provider.Open(n.entry.Source)
	if err != nil {
		return nil, syscall.EIO
	}
	defer f.Close()
	if size, err := f.ReadAt(dst, off); err != nil && !errors.Is(err, io.EOF) {
		return nil, syscall.EIO
	} else {
		return fuse.ReadResultData(dst[:size]), 0
	}
}

type rootNode struct {
	fs.Inode
	layers []image.LayerProvider
	files  map[string]image.Member
}

func (r *rootNode) OnAdd(ctx context.Context) {
	dirs := map[string]*fs.Inode{".": &r.Inode}
	for _, name := range slices.Sorted(maps.Keys(r.files)) {
		if name == "." {
			continue
		}
		p, e, typ := dirs[path.Dir(name)], r.files[name], uint32(syscall.S_IFREG)
		if e.Type == tar.TypeDir {
			typ = syscall.S_IFDIR
		} else if e.Type == tar.TypeSymlink {
			typ = syscall.S_IFLNK
		}
		node := p.NewPersistentInode(ctx, &fileNode{entry: e, provider: r.layers[e.Provider]}, fs.StableAttr{Mode: typ})
		p.AddChild(path.Base(name), node, false)
		if typ == syscall.S_IFDIR {
			dirs[name] = node
		}
	}
}

type counts struct{ bytes, requests atomic.Int64 }
type counter struct {
	io.ReadCloser
	c *counts
}

func (r counter) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.c.bytes.Add(int64(n))
	return n, err
}
func (c *counts) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := remote.DefaultTransport.RoundTrip(r)
	if err == nil {
		res.Body = counter{res.Body, c}
		c.requests.Add(1)
	}
	return res, err
}

func run() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.Join(err, r.(error))
		}
	}()
	ref, mode := flag.String("image", "", "OCI image reference"), flag.String("mode", "lazy", "full or lazy")
	parallel, base := flag.Int("instances", 1, "concurrent isolated workloads"), flag.String("temp-dir", "", "private cold store parent")
	flag.Parse()
	if *ref == "" || (*mode != "full" && *mode != "lazy") || *parallel < 1 || *parallel > 4 || flag.NArg() == 0 {
		return errors.New("expected -image, -mode full|lazy, -instances 1..4 and -- COMMAND")
	}
	temp := must(os.MkdirTemp(*base, "basalt-layer-bench-"))
	defer func() { err = errors.Join(err, filetree.RemoveTree(temp)) }()
	root, cache := filepath.Join(temp, "mnt"), filepath.Join(temp, "data")
	check(os.Mkdir(root, 0700))
	reference := must(name.ParseReference(*ref))
	auth := must(authn.DefaultKeychain.Resolve(reference.Context()))
	ctx, network, begin := context.Background(), new(counts), time.Now()
	layers, cfg, ranged, err := lazylayer.Resolve(ctx, reference, auth, network, cache, *mode == "lazy")
	check(err)
	srv := must(fs.Mount(root, &rootNode{layers: layers, files: must(image.MergeProviders(layers))}, &fs.Options{
		MountOptions: fuse.MountOptions{Options: []string{"ro", "nodev", "nosuid"}, FsName: "basalt-layers"}, NullPermissions: true,
	}))
	defer func() { err = errors.Join(err, srv.Unmount()) }()
	setup := time.Since(begin)
	var wg sync.WaitGroup
	fail, ends, gate := make([]error, *parallel), make([]int64, *parallel), make(chan struct{})
	for i := range *parallel {
		wg.Go(func() {
			<-gate
			args := []string{"--unshare-all", "--die-with-parent", "--ro-bind", root, "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--clearenv"}
			for _, kv := range cfg.Config.Env {
				if k, v, ok := strings.Cut(kv, "="); ok {
					args = append(args, "--setenv", k, v)
				}
			}
			if cfg.Config.WorkingDir != "" {
				args = append(args, "--chdir", cfg.Config.WorkingDir)
			}
			cmd := exec.CommandContext(ctx, "bwrap", append(append(args, "--"), flag.Args()...)...)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			fail[i], ends[i] = cmd.Run(), time.Since(begin).Milliseconds()
		})
	}
	close(gate)
	wg.Wait()
	check(errors.Join(fail...))
	disk := must(exec.Command("du", "-s", "--block-size=1", cache).Output())
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"image": *ref, "mode": *mode, "verified_range_layers": ranged, "instances": *parallel,
		"setup_ms": setup.Milliseconds(), "first_command_ms": ends,
		"registry_response_body_bytes": network.bytes.Load(), "http_responses": network.requests.Load(),
		"cache_disk_bytes": strings.Fields(string(disk))[0],
	})
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
