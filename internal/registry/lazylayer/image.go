package lazylayer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/hejw/basalt/internal/image"
)

// Resolve selects verified ranges for annotated layers. An unannotated layer
// uses the same content-addressed local representation as a normal pull.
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
	hc := &http.Client{Transport: rt}
	store := image.NewStore(cache)
	lock, err := store.LockLayers(true)
	if err != nil {
		return nil, nil, 0, err
	}
	defer lock.Close()
	providers := make([]image.LayerProvider, 0, len(manifest.Layers))
	ranged := 0
	for i, d := range manifest.Layers {
		if toc := d.Annotations["containerd.io/snapshot/stargz/toc.digest"]; lazy && toc != "" {
			u := fmt.Sprintf("%s://%s/v2/%s/blobs/%s", repo.Scheme(), repo.RegistryStr(), repo.RepositoryStr(), d.Digest)
			p, err := Open(ctx, hc, u, d.Size, toc, filepath.Join(cache, "chunks"))
			if err != nil {
				return nil, nil, 0, err
			}
			providers = append(providers, p)
			ranged++
			continue
		}
		diff := cfg.RootFS.DiffIDs[i].String()
		if !store.HasMetadata(diff) {
			l, err := img.LayerByDigest(d.Digest)
			if err != nil {
				return nil, nil, 0, err
			}
			rc, err := l.Uncompressed()
			if err != nil {
				return nil, nil, 0, err
			}
			err = store.IndexLayer(diff, rc)
			if err = errors.Join(err, rc.Close()); err != nil {
				return nil, nil, 0, err
			}
		}
		providers = append(providers, store.Layer(diff))
	}
	return providers, cfg, ranged, nil
}
