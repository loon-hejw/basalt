// Package lazylayer opens an eStargz layer over verified HTTP range reads.
package lazylayer

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/containerd/stargz-snapshotter/estargz"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/registry"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sync/singleflight"
)

var tocEntryKinds = map[string]byte{
	"dir": tar.TypeDir, "reg": tar.TypeReg, "symlink": tar.TypeSymlink,
	"hardlink": tar.TypeLink, "char": tar.TypeChar, "block": tar.TypeBlock, "fifo": tar.TypeFifo,
}

type Counts struct{ Requests, Bytes atomic.Int64 }

type rangeReader struct {
	mu     sync.RWMutex
	ctx    context.Context
	client *http.Client
	url    string
	size   int64
	counts *Counts
}

func (r *rangeReader) currentCtx() context.Context {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.ctx
}

func (r *rangeReader) setCtx(ctx context.Context) {
	r.mu.Lock()
	r.ctx = ctx
	r.mu.Unlock()
}

func (r *rangeReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative layer offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.size {
		return 0, io.EOF
	}
	want := min(int64(len(p)), r.size-off)
	req, err := http.NewRequestWithContext(r.currentCtx(), http.MethodGet, r.url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+want-1))
	req.Header.Set("Accept-Encoding", "identity")
	r.counts.Requests.Add(1)
	res, err := r.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != 206 || res.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", off, off+want-1, r.size) || res.ContentLength >= 0 && res.ContentLength != want {
		return 0, errors.New("registry returned an invalid layer range")
	}
	n, err := io.ReadFull(res.Body, p[:want])
	r.counts.Bytes.Add(int64(n))
	if err == nil && n < len(p) {
		err = io.EOF
	}
	return n, err
}

type Layer struct {
	reader   *estargz.Reader
	verifier estargz.TOCEntryVerifier
	cache    string
	fetch    singleflight.Group
	verified sync.Map
	cancel   context.CancelFunc
	Counts   Counts
}

func (l *Layer) Close() error {
	if l.cancel != nil {
		l.cancel()
	}
	return nil
}

func Open(ctx context.Context, hc *http.Client, url string, size int64, toc, cache string) (*Layer, error) {
	d, err := digest.Parse(toc)
	if err != nil || d.Algorithm() != digest.SHA256 || size < 1 {
		return nil, errors.New("expected a trusted SHA-256 TOC annotation and positive blob size")
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	layerCtx, cancel := context.WithCancel(context.Background())
	l := &Layer{cache: filepath.Join(cache, d.Encoded()), cancel: cancel}
	if err := os.MkdirAll(l.cache, 0700); err != nil {
		cancel()
		return nil, err
	}
	src := &rangeReader{ctx: ctx, client: hc, url: url, size: size, counts: &l.Counts}
	if l.reader, err = estargz.Open(io.NewSectionReader(src, 0, size)); err != nil {
		cancel()
		return nil, err
	}
	if l.verifier, err = l.reader.VerifyTOC(d); err != nil {
		cancel()
		return nil, err
	}
	src.setCtx(layerCtx)
	return l, nil
}

func (l *Layer) Entries() (map[string]image.Member, error) {
	root, ok := l.reader.Lookup("")
	if !ok {
		return nil, errors.New("missing eStargz root directory")
	}
	out := map[string]image.Member{}
	var walk func(string, *estargz.TOCEntry) error
	walk = func(parent string, dir *estargz.TOCEntry) error {
		var err error
		dir.ForeachChild(func(base string, e *estargz.TOCEntry) bool {
			name := path.Join(parent, base)
			if base == "." || base == ".." || strings.Contains(base, "/") || !filepath.IsLocal(name) {
				err = errors.New("invalid eStargz member path")
				return false
			}
			if name == estargz.TOCTarName || name == estargz.PrefetchLandmark || name == estargz.NoPrefetchLandmark {
				return true
			}
			kind, ok := tocEntryKinds[e.Type]
			if !ok {
				err = fmt.Errorf("unknown eStargz member %q", e.Type)
				return false
			}
			link := e.LinkName
			if e.Type == "reg" && e.Name != name {
				kind, link = tar.TypeLink, e.Name
			}
			out[name] = image.Member{Type: kind, Mode: e.Mode, UID: e.UID, GID: e.GID, Size: e.Size, Link: link, ModTime: e.ModTime()}
			if kind == tar.TypeDir {
				err = walk(name, e)
			}
			return err == nil
		})
		return err
	}
	return out, walk("", root)
}

type verifiedFile struct {
	layer  *Layer
	name   string
	reader *io.SectionReader
}

func (l *Layer) Open(name string) (image.LayerFile, error) {
	r, err := l.reader.OpenFile(name)
	if err != nil {
		return nil, err
	}
	return &verifiedFile{l, name, r}, nil
}

func (f *verifiedFile) Close() error { return nil }

func (f *verifiedFile) fetchChunk(entry *estargz.TOCEntry, key, cached string) error {
	_, err, _ := f.layer.fetch.Do(key, func() (any, error) {
		v, err := f.layer.verifier.Verifier(entry)
		if err != nil {
			return nil, err
		}
		if existing, e := os.Open(cached); e == nil {
			defer existing.Close()
			if n, err := io.Copy(v, io.LimitReader(existing, entry.ChunkSize+1)); err != nil {
				return nil, err
			} else if n != entry.ChunkSize || !v.Verified() {
				return nil, errors.New("cached eStargz chunk SHA-256 mismatch")
			}
			f.layer.verified.Store(key, true)
			return nil, nil
		} else if !errors.Is(e, os.ErrNotExist) {
			return nil, e
		}
		tmp, err := os.CreateTemp(f.layer.cache, ".chunk-")
		if err != nil {
			return nil, err
		}
		defer os.Remove(tmp.Name())
		n, err := io.CopyN(io.MultiWriter(tmp, v), io.NewSectionReader(f.reader, entry.ChunkOffset, entry.ChunkSize), entry.ChunkSize)
		if err = errors.Join(err, tmp.Close()); err != nil {
			return nil, err
		}
		if n != entry.ChunkSize || !v.Verified() {
			return nil, errors.New("eStargz chunk SHA-256 mismatch")
		}
		if err := os.Rename(tmp.Name(), cached); err != nil {
			return nil, err
		}
		f.layer.verified.Store(key, true)
		return nil, nil
	})
	return err
}

func (f *verifiedFile) ReadAt(dst []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative file offset")
	}
	total := 0
	for len(dst) > 0 {
		if off >= f.reader.Size() {
			return total, io.EOF
		}
		entry, ok := f.layer.reader.ChunkEntryForOffset(f.name, off)
		if !ok || entry.ChunkSize <= 0 {
			return total, errors.New("missing eStargz chunk")
		}
		key := fmt.Sprintf("%d-%d", entry.Offset, entry.InnerOffset)
		cached := filepath.Join(f.layer.cache, key)
		var chunk *os.File
		if _, ok := f.layer.verified.Load(key); ok {
			if existing, err := os.Open(cached); err == nil {
				chunk = existing
			} else {
				f.layer.verified.Delete(key)
			}
		}
		if chunk == nil {
			if err := f.fetchChunk(entry, key, cached); err != nil {
				return total, err
			}
			var err error
			if chunk, err = os.Open(cached); err != nil {
				return total, err
			}
		}
		in := off - entry.ChunkOffset
		if in < 0 || in >= entry.ChunkSize {
			chunk.Close()
			return total, errors.New("invalid eStargz chunk boundaries")
		}
		n, err := chunk.ReadAt(dst[:min(int64(len(dst)), entry.ChunkSize-in)], in)
		chunk.Close()
		total, off, dst = total+n, off+int64(n), dst[n:]
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// Resolve selects verified ranges for annotated layers; unannotated layers fall back to content-addressed local storage.
func Resolve(ctx context.Context, ref name.Reference, auth authn.Authenticator, base http.RoundTripper, cache string, lazy bool) ([]image.LayerProvider, *v1.ConfigFile, int, error) {
	if base == nil {
		base = remote.DefaultTransport
	}
	img, err := remote.Image(ref, remote.WithContext(ctx), remote.WithAuth(auth), remote.WithTransport(base), remote.WithPlatform(v1.Platform{OS: "linux", Architecture: runtime.GOARCH}))
	if err != nil {
		return nil, nil, 0, err
	}
	manifest, err := img.Manifest()
	if err != nil {
		return nil, nil, 0, err
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, nil, 0, err
	}
	if len(manifest.Layers) != len(cfg.RootFS.DiffIDs) {
		return nil, nil, 0, errors.New("manifest/config layer count differs")
	}
	repo := ref.Context()
	rt, err := transport.NewWithContext(ctx, repo.Registry, auth, base, []string{repo.Scope(transport.PullScope)})
	if err != nil {
		return nil, nil, 0, err
	}
	hc, store := &http.Client{Transport: rt}, image.NewStore(cache)
	lock, err := store.LockLayers(true)
	if err != nil {
		return nil, nil, 0, err
	}
	defer lock.Close()
	providers, ranged := make([]image.LayerProvider, 0, len(manifest.Layers)), 0
	for i, d := range manifest.Layers {
		if toc := d.Annotations["containerd.io/snapshot/stargz/toc.digest"]; lazy && toc != "" {
			u := fmt.Sprintf("%s://%s/v2/%s/blobs/%s", repo.Scheme(), repo.RegistryStr(), repo.RepositoryStr(), d.Digest)
			p, err := Open(ctx, hc, u, d.Size, toc, filepath.Join(cache, "chunks"))
			if err != nil {
				return nil, nil, 0, err
			}
			providers, ranged = append(providers, p), ranged+1
			continue
		}
		diff := cfg.RootFS.DiffIDs[i].String()
		if !store.HasMetadata(diff) {
			l, err := img.LayerByDigest(d.Digest)
			if err != nil {
				return nil, nil, 0, err
			}
			if err := registry.IndexUncompressedLayer(store, l, diff); err != nil {
				return nil, nil, 0, err
			}
		}
		providers = append(providers, store.Layer(diff))
	}
	return providers, cfg, ranged, nil
}
