// Package registry pulls images from OCI registries using go-containerregistry
// and stores them as content-addressed layers in the image store.
package registry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/hejw/basalt/internal/auth"
	"github.com/hejw/basalt/internal/image"
)

// PulledImage summarizes a completed pull.
type PulledImage struct {
	Name     string
	Tag      string
	Digest   string
	Registry string
	Platform string
	Layers   []string // diffIDs, bottom->top
}

func Registry(ref string) (string, error) {
	r, err := name.ParseReference(ref, name.Insecure)
	if err != nil {
		return "", err
	}
	return r.Context().RegistryStr(), nil
}

// Pull fetches ref for the given platform ("os/arch", empty = host linux),
// extracts its layers into store, writes a manifest, and returns a summary.
func Pull(store *image.Store, ref, platform string, creds auth.Credentials) (*PulledImage, error) {
	return pull(context.Background(), store, ref, platform, creds, false)
}

func pull(ctx context.Context, store *image.Store, ref, platform string, creds auth.Credentials, metadata bool) (*PulledImage, error) {
	r, err := name.ParseReference(ref)
	if err != nil {
		return nil, fmt.Errorf("parse ref %q: %w", ref, err)
	}

	localRef, err := image.ParseReference(ref)
	if err != nil {
		return nil, err
	}
	plat, err := parsePlatform(platform)
	if err != nil {
		return nil, err
	}

	authOpt := remote.WithAuth(authn.FromConfig(authn.AuthConfig{Username: creds.Username, Password: creds.Password}))
	if creds.IsEmpty() {
		authOpt = remote.WithAuthFromKeychain(authn.DefaultKeychain)
	}

	img, err := remote.Image(r, authOpt, remote.WithPlatform(plat), remote.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("fetch image: %w", err)
	}

	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("read image config: %w", err)
	}

	layers, err := img.Layers()
	if err != nil {
		return nil, fmt.Errorf("read layers: %w", err)
	}

	diffIDs := make([]string, 0, len(layers))
	if len(cfg.RootFS.DiffIDs) != len(layers) {
		return nil, fmt.Errorf("layer count differs from image config")
	}
	lock, err := store.LockLayers(true)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	for i, l := range layers {
		if metadata && !store.HasMetadata(cfg.RootFS.DiffIDs[i].String()) {
			rc, e := l.Uncompressed()
			if e != nil {
				return nil, e
			}
			e = store.IndexLayer(cfg.RootFS.DiffIDs[i].String(), rc)
			closed := rc.Close()
			if e = errors.Join(e, closed); e != nil {
				return nil, e
			}
		}
		diffID, err := storeLayer(store, l, cfg.RootFS.DiffIDs[i].String())
		if err != nil {
			return nil, err
		}
		diffIDs = append(diffIDs, diffID)
	}

	digest, err := img.Digest()
	if err != nil {
		return nil, err
	}
	rawConfig, err := img.RawConfigFile()
	if err != nil {
		return nil, err
	}
	m := image.ImageManifest{RawConfig: rawConfig, ManifestDigest: digest.String(),
		Name: localRef.Repository, Tag: localRef.Tag, Digest: localRef.Digest,
		Registry:   r.Context().RegistryStr(),
		Platform:   plat.OS + "/" + plat.Architecture,
		Env:        cfg.Config.Env,
		Entrypoint: cfg.Config.Entrypoint,
		Cmd:        cfg.Config.Cmd,
		WorkingDir: cfg.Config.WorkingDir,
		Layers:     diffIDs,
		PulledAt:   time.Now().UTC(),
	}
	if err := store.WriteImageManifest(m); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}

	return &PulledImage{
		Name: m.Name, Tag: m.Tag, Digest: m.Digest, Registry: m.Registry,
		Platform: m.Platform, Layers: diffIDs,
	}, nil
}

// storeLayer extracts one layer into the content-addressed store and returns
// its diffID. The reader is closed before returning so layers are processed
// one at a time rather than all held open at once.
func storeLayer(store *image.Store, l v1.Layer, diffID string) (string, error) {
	present, err := store.HasLayer(diffID)
	if err != nil || present {
		return diffID, err
	}
	rc, err := l.Uncompressed()
	if err != nil {
		return "", fmt.Errorf("open layer %s: %w", diffID, err)
	}
	defer rc.Close()
	if err := store.StoreLayerKnown(diffID, rc); err != nil {
		return "", fmt.Errorf("store layer %s: %w", diffID, err)
	}
	return diffID, nil
}

func parsePlatform(s string) (v1.Platform, error) {
	if s == "" {
		return v1.Platform{OS: "linux", Architecture: runtime.GOARCH}, nil
	}
	parts := strings.SplitN(s, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return v1.Platform{}, fmt.Errorf("invalid platform %q (want os/arch)", s)
	}
	return v1.Platform{OS: parts[0], Architecture: parts[1]}, nil
}

// Ensure resolves a cached image or pulls it for this node. Old registry layers
// that predate the ownership index are hydrated before materialization.
func Ensure(ctx context.Context, store *image.Store, raw string) (image.ImageManifest, error) {
	ref, err := image.ParseReference(raw)
	if err != nil {
		return image.ImageManifest{}, err
	}
	m, err := store.Lookup(ref)
	if err == nil && (m.Platform == "local" || m.Platform == "linux/"+runtime.GOARCH) {
		complete := true
		for _, layer := range m.Layers {
			if !store.HasMetadata(layer) {
				complete = false
				break
			}
		}
		if complete || m.Registry == "local" {
			return m, nil
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return m, err
	}
	reg, err := Registry(raw)
	if err != nil {
		return m, err
	}
	creds := auth.Resolve(auth.DefaultPath(), reg, auth.Credentials{}, nil)
	if _, err = pull(ctx, store, raw, "", creds, true); err != nil {
		return m, err
	}
	return store.Lookup(ref)
}
