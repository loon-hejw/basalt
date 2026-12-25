// Command prepare downloads a public image into an offline OCI layout,
// converting layers to eStargz for repeatable full-versus-range measurements.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/containerd/stargz-snapshotter/estargz"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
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

func convert(src, dir, arch string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = r.(error)
		}
	}()
	img := must(remote.Image(must(name.ParseReference(src)), remote.WithAuthFromKeychain(authn.DefaultKeychain),
		remote.WithPlatform(v1.Platform{OS: "linux", Architecture: arch}), remote.WithContext(context.Background())))
	cfg := must(img.ConfigFile())
	if cfg.Architecture != arch {
		return fmt.Errorf("source is %s, expected %s", cfg.Architecture, arch)
	}
	layers := must(img.Layers())
	check(os.Mkdir(dir, 0700))
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(dir)
		}
	}()
	dst := must(layout.Write(dir, empty.Index))
	work := must(os.MkdirTemp(dir, ".convert-"))
	defer os.RemoveAll(work)
	root := mutate.MediaType(empty.Image, types.OCIManifestSchema1)
	var diffs []v1.Hash
	var network, total int64
	for i, l := range layers {
		func() {
			f := must(os.CreateTemp(work, "input-"))
			defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
			rc := must(l.Compressed())
			n, cpErr := io.Copy(f, rc)
			check(errors.Join(cpErr, rc.Close()))
			blob := must(estargz.Build(io.NewSectionReader(f, 0, n), estargz.WithChunkSize(256<<10)))
			defer blob.Close()
			output := filepath.Join(work, fmt.Sprintf("layer-%d.gz", i))
			to := must(os.Create(output))
			_, cpErr = io.Copy(to, blob)
			check(errors.Join(cpErr, to.Close()))
			layer := must(tarball.LayerFromFile(output, tarball.WithMediaType(types.OCILayer)))
			root = must(mutate.Append(root, mutate.Addendum{
				Layer: layer, MediaType: types.OCILayer,
				Annotations: map[string]string{"containerd.io/snapshot/stargz/toc.digest": blob.TOCDigest().String()},
			}))
			diffs = append(diffs, must(v1.NewHash(blob.DiffID().String())))
			raw := must(l.Uncompressed())
			sz, cpErr := io.Copy(io.Discard, raw)
			check(errors.Join(cpErr, raw.Close()))
			network, total = network+n, total+sz
		}()
	}
	cfg.RootFS.DiffIDs = diffs
	root = must(mutate.ConfigFile(root, cfg))
	check(dst.AppendImage(root, layout.WithPlatform(v1.Platform{OS: "linux", Architecture: arch})))
	published = true
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"source": src, "digest": must(img.Digest()).String(), "estargz_digest": must(root.Digest()).String(),
		"arch": arch, "source_compressed_bytes": network, "source_uncompressed_bytes": total,
	})
}

var sha = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

func serve(dir, addr string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = r.(error)
		}
	}()
	if ip, _, err := net.SplitHostPort(addr); err != nil || !net.ParseIP(ip).IsLoopback() {
		return errors.New("test registry must listen on loopback")
	}
	im := must(must(must(layout.FromPath(dir)).ImageIndex()).IndexManifest())
	if len(im.Manifests) != 1 {
		return errors.New("expected one prepared platform")
	}
	desc := im.Manifests[0]
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "HEAD" && r.Method != "GET" {
			http.Error(w, "read only", 405)
			return
		}
		if r.URL.Path == "/v2/" {
			w.WriteHeader(200)
			return
		}
		var digest string
		if tag, ok := strings.CutPrefix(r.URL.Path, "/v2/ml/model/manifests/"); ok && (tag == "test" || tag == desc.Digest.String()) {
			digest = desc.Digest.String()
			w.Header().Set("Content-Type", string(desc.MediaType))
		} else if id, ok := strings.CutPrefix(r.URL.Path, "/v2/ml/model/blobs/"); ok && sha.MatchString(id) {
			digest = id
		} else {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		http.ServeFile(w, r, filepath.Join(dir, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:")))
	})
	return (&http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}).ListenAndServe()
}

func main() {
	image, dir := flag.String("image", "", "public OCI source"), flag.String("layout", "", "private OCI layout directory")
	arch, addr := flag.String("arch", "arm64", "source architecture"), flag.String("serve", "", "serve existing layout on loopback host:port")
	flag.Parse()
	var err error
	switch {
	case *dir == "":
		err = errors.New("expected -layout")
	case *addr != "":
		err = serve(*dir, *addr)
	case *image != "":
		err = convert(*image, *dir, *arch)
	default:
		err = errors.New("expected -image or -serve")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
