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

type fileNode struct {
	fs.Inode
	entry    image.Member
	provider image.LayerProvider
}

func (n *fileNode) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	e := n.entry
	out.Mode = uint32(e.Mode) & 07777
	out.Size = uint64(e.Size)
	out.Uid = uint32(e.UID)
	out.Gid = uint32(e.GID)
	if !e.ModTime.IsZero() {
		out.SetTimes(nil, &e.ModTime, nil)
	}
	return 0
}
func (n *fileNode) Readlink(context.Context) ([]byte, syscall.Errno) { return []byte(n.entry.Link), 0 }
func (n *fileNode) Read(ctx context.Context, fh fs.FileHandle, dst []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	f, err := n.provider.Open(n.entry.Source)
	if err != nil {
		return nil, syscall.EIO
	}
	defer f.Close()
	size, err := f.ReadAt(dst, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, syscall.EIO
	}
	return fuse.ReadResultData(dst[:size]), 0
}

type rootNode struct {
	fs.Inode
	layers []image.LayerProvider
	files  map[string]image.Member
}

func (r *rootNode) OnAdd(ctx context.Context) {
	dirs := map[string]*fs.Inode{".": &r.Inode}
	keys := make([]string, 0, len(r.files))
	for s := range r.files {
		if s != "." {
			keys = append(keys, s)
		}
	}
	slices.Sort(keys)
	for _, name := range keys {
		p := dirs[path.Dir(name)]
		e := r.files[name]
		typ := uint32(syscall.S_IFREG)
		switch e.Type {
		case tar.TypeDir:
			typ = syscall.S_IFDIR
		case tar.TypeSymlink:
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
	ref := flag.String("image", "", "OCI image reference")
	mode := flag.String("mode", "lazy", "full or lazy")
	parallel := flag.Int("instances", 1, "concurrent isolated workloads")
	base := flag.String("temp-dir", "", "private cold store parent")
	flag.Parse()
	if *ref == "" || (*mode != "full" && *mode != "lazy") || *parallel < 1 || *parallel > 4 || flag.NArg() == 0 {
		return errors.New("expected -image, -mode full|lazy, -instances 1..4 and -- COMMAND")
	}
	temp, err := os.MkdirTemp(*base, "basalt-layer-bench-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, filetree.RemoveTree(temp)) }()
	root, cache := filepath.Join(temp, "mnt"), filepath.Join(temp, "data")
	if err = os.Mkdir(root, 0700); err != nil {
		return err
	}
	reference, err := name.ParseReference(*ref)
	if err != nil {
		return err
	}
	auth, err := authn.DefaultKeychain.Resolve(reference.Context())
	if err != nil {
		return err
	}
	ctx := context.Background()
	network := new(counts)
	begin := time.Now()
	layers, cfg, ranged, err := lazylayer.Resolve(ctx, reference, auth, network, cache, *mode == "lazy")
	if err != nil {
		return err
	}
	files, err := image.MergeProviders(layers)
	if err != nil {
		return err
	}
	srv, err := fs.Mount(root, &rootNode{layers: layers, files: files}, &fs.Options{MountOptions: fuse.MountOptions{Options: []string{"ro", "nodev", "nosuid"}, FsName: "basalt-layers"}, NullPermissions: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, srv.Unmount()) }()
	setup := time.Since(begin)
	var wg sync.WaitGroup
	fail := make([]error, *parallel)
	ends := make([]int64, *parallel)
	gate := make(chan struct{})
	for i := range *parallel {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			args := []string{"--unshare-all", "--die-with-parent", "--ro-bind", root, "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--clearenv"}
			for _, kv := range cfg.Config.Env {
				k, v, ok := strings.Cut(kv, "=")
				if ok {
					args = append(args, "--setenv", k, v)
				}
			}
			if cfg.Config.WorkingDir != "" {
				args = append(args, "--chdir", cfg.Config.WorkingDir)
			}
			args = append(args, "--")
			args = append(args, flag.Args()...)
			cmd := exec.CommandContext(ctx, "bwrap", args...)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			fail[i] = cmd.Run()
			ends[i] = time.Since(begin).Milliseconds()
		}()
	}
	close(gate)
	wg.Wait()
	if err = errors.Join(fail...); err != nil {
		return err
	}
	disk, err := exec.Command("du", "-s", "--block-size=1", cache).Output()
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"image": *ref, "mode": *mode, "verified_range_layers": ranged, "instances": *parallel, "setup_ms": setup.Milliseconds(), "first_command_ms": ends, "registry_response_body_bytes": network.bytes.Load(), "http_responses": network.requests.Load(), "cache_disk_bytes": strings.Fields(string(disk))[0]})
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
