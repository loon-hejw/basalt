// Package image manages container images: on-disk layout, tar import, and
// overlayfs mounting.
package image

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/hejw/basalt/internal/core/storage"
)

// DefaultRoot is the default on-disk location for image and container data.
const DefaultRoot = storage.DefaultRoot

// Store is the on-disk image/container data store rooted at Root.
type Store struct {
	Root string
}

// NewStore returns a Store rooted at the given directory.
func NewStore(root string) *Store {
	return &Store{Root: root}
}

// DefaultStore returns a Store rooted at DefaultRoot.
func DefaultStore() *Store {
	return &Store{Root: DefaultRoot}
}

// ImageDir returns <root>/images/<name>/<tag>.
func (s *Store) ImageDir(name, tag string) string {
	return filepath.Join(s.Root, "images", name, tag)
}

// ImageManifestPath returns the basalt manifest path for an image.
func (s *Store) ImageManifestPath(name, tag string) string {
	return filepath.Join(s.ImageDir(name, tag), "manifest.json")
}

// LayerPath returns the content-addressed directory for a layer's diffID.
// A leading "sha256:" algorithm prefix is accepted and stripped.
func (s *Store) LayerPath(diffID string) string {
	return filepath.Join(s.Root, "layers", "sha256", layerHex(diffID))
}

// LockLayers coordinates layer publishers with garbage collection across CLI processes.
func (s *Store) LockLayers(shared bool) (*os.File, error) {
	return storage.Lock(filepath.Join(s.Root, "layers.lock"), shared, 0755)
}

type Reference struct{ Repository, Tag, Digest string }

func (r Reference) String() string {
	if r.Digest != "" {
		return r.Repository + "@" + r.Digest
	}
	return r.Repository + ":" + r.Tag
}

func (r Reference) key() string {
	if r.Digest != "" {
		return "@" + r.Digest
	}
	return r.Tag
}

var tagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var repositoryPart = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._-]+)[a-z0-9]+)*$`)

func ParseReference(raw string) (Reference, error) {
	base, digest, byDigest := strings.Cut(raw, "@")
	r := Reference{Repository: base, Tag: "latest"}
	if colon := strings.LastIndex(base, ":"); colon > strings.LastIndex(base, "/") {
		r.Repository = base[:colon]
		if tag := base[colon+1:]; tag != "" {
			r.Tag = tag
		}
	}
	if !tagPattern.MatchString(r.Tag) || !filepath.IsLocal(r.Repository) {
		return Reference{}, fmt.Errorf("invalid image reference %q", raw)
	}
	parts := strings.Split(r.Repository, "/")
	for i, part := range parts {
		if i == 0 && len(parts) > 1 && strings.ContainsAny(part, ".:") {
			if _, err := name.NewRegistry(part); err != nil || part == "." || part == ".." {
				return Reference{}, fmt.Errorf("invalid registry in %q", raw)
			}
			continue
		}
		if !repositoryPart.MatchString(part) {
			return Reference{}, fmt.Errorf("invalid repository in %q", raw)
		}
	}
	if byDigest {
		if !digestPattern.MatchString(digest) {
			return Reference{}, fmt.Errorf("invalid image digest %q", digest)
		}
		r.Tag = ""
		r.Digest = digest
	}
	return r, nil
}
