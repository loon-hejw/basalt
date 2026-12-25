// Package image manages container images: on-disk layout, tar import, and overlayfs mounting.
package image

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/core/storage"
)

const DefaultRoot = storage.DefaultRoot

type Store struct{ Root string }

func NewStore(root string) *Store                       { return &Store{Root: root} }
func DefaultStore() *Store                              { return NewStore(DefaultRoot) }
func (s *Store) ImageDir(name, tag string) string       { return filepath.Join(s.Root, "images", name, tag) }
func (s *Store) ImageManifestPath(name, tag string) string { return filepath.Join(s.ImageDir(name, tag), "manifest.json") }
func (s *Store) LayerPath(diffID string) string         { return filepath.Join(s.Root, "layers", "sha256", layerHex(diffID)) }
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

func validDigest(s string) bool {
	hex, ok := strings.CutPrefix(s, "sha256:")
	return ok && filetree.DigestValid(hex)
}

var (
	tagPattern     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	repositoryPart = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._-]+)[a-z0-9]+)*$`)
)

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
		if !validDigest(digest) {
			return Reference{}, fmt.Errorf("invalid image digest %q", digest)
		}
		r.Tag, r.Digest = "", digest
	}
	return r, nil
}

func buildOverlayOptions(lowers []string, upper, work string) string {
	escape := strings.NewReplacer("\\", "\\\\", ",", "\\,", ":", "\\:")
	paths := make([]string, len(lowers))
	for i, p := range lowers {
		paths[i] = escape.Replace(p)
	}
	return fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", strings.Join(paths, ":"), escape.Replace(upper), escape.Replace(work))
}
