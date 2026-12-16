package image

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

const maxImageMetadata = 16 << 20

func blobName(d digest.Digest) (string, error) {
	if !digestPattern.MatchString(string(d)) {
		return "", fmt.Errorf("invalid OCI digest %q", d)
	}
	return "blobs/sha256/" + d.Encoded(), nil
}

func archiveFiles(ctx context.Context, in io.Reader, dir string) error {
	buf := bufio.NewReader(in)
	var r io.Reader = buf
	if sig, _ := buf.Peek(2); len(sig) == 2 && sig[0] == 0x1f && sig[1] == 0x8b {
		gz, err := gzip.NewReader(buf)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	}
	tr := tar.NewReader(r)
	if err := os.MkdirAll(filepath.Join(dir, "blobs", "sha256"), 0700); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(h.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("invalid OCI archive member %q", h.Name)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if name != "index.json" && name != "oci-layout" && !strings.HasPrefix(name, "blobs/sha256/") {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return fmt.Errorf("expected regular OCI member %q", name)
		}
		var expected string
		if strings.HasPrefix(name, "blobs/") {
			expected = strings.TrimPrefix(name, "blobs/sha256/")
			if !digestPattern.MatchString("sha256:" + expected) {
				return fmt.Errorf("invalid blob path %q", name)
			}
		} else if h.Size > maxImageMetadata {
			return errors.New("OCI metadata exceeds size limit")
		}
		target := filepath.Join(dir, name)
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if errors.Is(err, os.ErrExist) && expected != "" {
			hash := sha256.New()
			if _, err = io.Copy(hash, tr); err != nil {
				return err
			}
			if hex.EncodeToString(hash.Sum(nil)) != expected {
				return fmt.Errorf("OCI blob digest mismatch: %s", name)
			}
			continue
		}
		if err != nil {
			return err
		}
		hash := sha256.New()
		_, err = io.Copy(io.MultiWriter(f, hash), tr)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		if expected != "" && hex.EncodeToString(hash.Sum(nil)) != expected {
			return fmt.Errorf("OCI blob digest mismatch: %s", name)
		}
	}
}

func descriptorFile(dir string, d oci.Descriptor) (*os.File, error) {
	name, err := blobName(d.Digest)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || st.Size() != d.Size {
		f.Close()
		return nil, fmt.Errorf("OCI descriptor size mismatch for %s", d.Digest)
	}
	return f, nil
}

func descriptorJSON(dir string, d oci.Descriptor, out any) error {
	if d.Size > maxImageMetadata {
		return errors.New("OCI descriptor metadata exceeds size limit")
	}
	f, err := descriptorFile(dir, d)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func chooseImage(dir string, entries []oci.Descriptor, platform, ref string, depth int) (oci.Descriptor, error) {
	var selected oci.Descriptor
	if depth > 8 {
		return selected, errors.New("OCI index nesting exceeds limit")
	}
	var candidates []oci.Descriptor
	for _, d := range entries {
		if d.Platform != nil && d.Platform.OS+"/"+d.Platform.Architecture != platform {
			continue
		}
		switch d.MediaType {
		case oci.MediaTypeImageIndex, "application/vnd.docker.distribution.manifest.list.v2+json":
			var idx oci.Index
			if err := descriptorJSON(dir, d, &idx); err != nil {
				return selected, err
			}
			nested, err := chooseImage(dir, idx.Manifests, platform, ref, depth+1)
			if errors.Is(err, errPlatformNotFound) {
				continue
			}
			if err != nil {
				return selected, err
			}
			if nested.Annotations[oci.AnnotationRefName] == "" {
				nested.Annotations = d.Annotations
			}
			d = nested
		case oci.MediaTypeImageManifest, "application/vnd.docker.distribution.manifest.v2+json":
			var m oci.Manifest
			if err := descriptorJSON(dir, d, &m); err != nil {
				return selected, err
			}
			var img oci.Image
			if err := descriptorJSON(dir, m.Config, &img); err != nil {
				return selected, err
			}
			if img.OS+"/"+img.Architecture != platform {
				continue
			}
		default:
			continue
		}
		if ref != "" && d.Annotations[oci.AnnotationRefName] == ref {
			return d, nil
		}
		candidates = append(candidates, d)
	}
	if len(candidates) == 0 {
		return selected, errPlatformNotFound
	}
	if len(candidates) > 1 {
		return selected, errors.New("multiple OCI images match; specify an archived name and tag")
	}
	return candidates[0], nil
}

var errPlatformNotFound = errors.New("platform unavailable in OCI archive")

// LoadArchive verifies each content-addressed blob before it publishes a tag.
func (s *Store) LoadArchive(ctx context.Context, in io.Reader, ref, platform string) (ImageManifest, error) {
	var record ImageManifest
	dir, err := os.MkdirTemp("", "basalt-oci-load-")
	if err != nil {
		return record, err
	}
	defer os.RemoveAll(dir)
	if err := archiveFiles(ctx, in, dir); err != nil {
		return record, err
	}
	var layout oci.ImageLayout
	b, err := os.ReadFile(filepath.Join(dir, "oci-layout"))
	if err != nil {
		return record, err
	}
	if err = json.Unmarshal(b, &layout); err != nil || layout.Version != oci.ImageLayoutVersion {
		return record, errors.New("unsupported OCI image layout")
	}
	b, err = os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		return record, err
	}
	var idx oci.Index
	if err = json.Unmarshal(b, &idx); err != nil || idx.SchemaVersion != 2 {
		return record, errors.New("invalid OCI image index")
	}
	if platform == "" {
		platform = "linux/" + runtime.GOARCH
	}
	desc, err := chooseImage(dir, idx.Manifests, platform, ref, 0)
	if err != nil {
		return record, err
	}
	if ref == "" {
		ref = desc.Annotations[oci.AnnotationRefName]
	}
	if ref == "" {
		return record, errors.New("unlabelled OCI archive requires a destination name and tag")
	}
	tag, err := ParseReference(ref)
	if err != nil || tag.Digest != "" {
		return record, fmt.Errorf("invalid destination tag %q", ref)
	}
	var manifest oci.Manifest
	if err := descriptorJSON(dir, desc, &manifest); err != nil {
		return record, err
	}
	var raw json.RawMessage
	if err := descriptorJSON(dir, manifest.Config, &raw); err != nil {
		return record, err
	}
	var cfg oci.Image
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return record, err
	}
	if cfg.RootFS.Type != "layers" || len(cfg.RootFS.DiffIDs) != len(manifest.Layers) {
		return record, errors.New("OCI rootfs and layer descriptors disagree")
	}
	lock, err := s.LockLayers(true)
	if err != nil {
		return record, err
	}
	defer lock.Close()
	for i, d := range manifest.Layers {
		if err := ctx.Err(); err != nil {
			return record, err
		}
		id := cfg.RootFS.DiffIDs[i].String()
		if !digestPattern.MatchString(id) {
			return record, errors.New("invalid OCI diffID")
		}
		if err = s.loadArchiveLayer(dir, d, id); err != nil {
			return record, err
		}
		record.Layers = append(record.Layers, id)
	}
	record.Name, record.Tag, record.Registry, record.Platform = tag.Repository, tag.Tag, "local", platform
	record.RawConfig, record.ManifestDigest, record.PulledAt = raw, desc.Digest.String(), time.Now().UTC()
	record.Env, record.Entrypoint, record.Cmd, record.WorkingDir = cfg.Config.Env, cfg.Config.Entrypoint, cfg.Config.Cmd, cfg.Config.WorkingDir
	return record, s.WriteImageManifest(record)
}

func (s *Store) loadArchiveLayer(dir string, d oci.Descriptor, id string) error {
	f, err := descriptorFile(dir, d)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	switch d.MediaType {
	case oci.MediaTypeImageLayer, "application/vnd.docker.image.rootfs.diff.tar":
	case oci.MediaTypeImageLayerGzip, "application/vnd.docker.image.rootfs.diff.tar.gzip":
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	case oci.MediaTypeImageLayerZstd:
		z, err := zstd.NewReader(f)
		if err != nil {
			return err
		}
		defer z.Close()
		r = z
	default:
		return fmt.Errorf("unsupported OCI layer type %q", d.MediaType)
	}
	return s.IndexLayer(id, r)
}

func (s *Store) writeLayer(ctx context.Context, id string, out io.Writer) error {
	members, err := s.layerMembers(id)
	if err != nil {
		return err
	}
	names := slices.Sorted(maps.Keys(members))
	// Hard-link targets must have appeared when a streaming importer sees the link.
	slices.SortStableFunc(names, func(a, b string) int {
		la, lb := members[a].Type == tar.TypeLink, members[b].Type == tar.TypeLink
		if la == lb {
			return 0
		}
		if la {
			return 1
		}
		return -1
	})
	tw := tar.NewWriter(out)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		m := members[name]
		var pax map[string]string
		if len(m.Xattrs) > 0 {
			pax = make(map[string]string, len(m.Xattrs))
			for k, v := range m.Xattrs {
				pax["SCHILY.xattr."+k] = v
			}
		}
		h := &tar.Header{Name: name, Typeflag: m.Type, Mode: m.Mode, Uid: m.UID, Gid: m.GID, ModTime: m.ModTime, Linkname: m.Link, Size: m.Size, Devmajor: m.DevMajor, Devminor: m.DevMinor, PAXRecords: pax, Format: tar.FormatPAX}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if m.Type == tar.TypeReg || m.Type == tar.TypeRegA {
			m.layerRoot = s.LayerPath(id)
			m.Source = filepath.Join(m.layerRoot, name)
			f, err := m.OpenRegular()
			if err != nil {
				return err
			}
			_, err = io.CopyN(tw, f, m.Size)
			if err = errors.Join(err, f.Close()); err != nil {
				return err
			}
		}
	}
	return tw.Close()
}

// SaveArchive preserves layer boundaries and rebuilds descriptors for the exported tar streams.
func (s *Store) SaveArchive(ctx context.Context, ref string, out io.Writer) error {
	key, err := ParseReference(ref)
	if err != nil {
		return err
	}
	l, err := s.LockLayers(true)
	if err != nil {
		return err
	}
	defer l.Close()
	m, err := s.Lookup(key)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(out)
	written := map[string]bool{}
	write := func(name string, n int64, r io.Reader) error {
		if written[name] {
			return nil
		}
		written[name] = true
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Typeflag: tar.TypeReg, Size: n}); err != nil {
			return err
		}
		_, err := io.CopyN(tw, r, n)
		return err
	}
	blob := func(typ string, data []byte) (oci.Descriptor, error) {
		d := oci.Descriptor{MediaType: typ, Size: int64(len(data)), Digest: digest.FromBytes(data)}
		n, _ := blobName(d.Digest)
		return d, write(n, d.Size, strings.NewReader(string(data)))
	}
	if err := write("oci-layout", int64(len(layoutVersion)), strings.NewReader(layoutVersion)); err != nil {
		return err
	}
	manifest := oci.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: oci.MediaTypeImageManifest, Layers: []oci.Descriptor{}}
	root := oci.RootFS{Type: "layers", DiffIDs: []digest.Digest{}}
	for _, id := range m.Layers {
		d, err := s.exportLayer(ctx, id, write)
		if err != nil {
			return err
		}
		manifest.Layers = append(manifest.Layers, d)
		root.DiffIDs = append(root.DiffIDs, d.Digest)
	}
	var config map[string]json.RawMessage
	if len(m.RawConfig) > 0 {
		if err = json.Unmarshal(m.RawConfig, &config); err != nil {
			return err
		}
	} else {
		osName, arch, ok := strings.Cut(m.Platform, "/")
		if !ok {
			osName, arch = "linux", runtime.GOARCH
		}
		config = map[string]json.RawMessage{}
		config["os"], _ = json.Marshal(osName)
		config["architecture"], _ = json.Marshal(arch)
		config["config"], _ = json.Marshal(oci.ImageConfig{Env: m.Env, Cmd: m.Cmd, Entrypoint: m.Entrypoint, WorkingDir: m.WorkingDir})
	}
	config["rootfs"], _ = json.Marshal(root)
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	manifest.Config, err = blob(oci.MediaTypeImageConfig, data)
	if err != nil {
		return err
	}
	data, err = json.Marshal(manifest)
	if err != nil {
		return err
	}
	desc, err := blob(oci.MediaTypeImageManifest, data)
	if err != nil {
		return err
	}
	desc.Annotations = map[string]string{oci.AnnotationRefName: ref}
	idx := oci.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: oci.MediaTypeImageIndex, Manifests: []oci.Descriptor{desc}}
	data, err = json.Marshal(idx)
	if err != nil {
		return err
	}
	if err := write("index.json", int64(len(data)), strings.NewReader(string(data))); err != nil {
		return err
	}
	return tw.Close()
}

const layoutVersion = `{"imageLayoutVersion":"1.0.0"}`

func (s *Store) exportLayer(ctx context.Context, id string, write func(string, int64, io.Reader) error) (oci.Descriptor, error) {
	var d oci.Descriptor
	f, err := os.CreateTemp("", "basalt-oci-layer-")
	if err != nil {
		return d, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	hash := sha256.New()
	if err := s.writeLayer(ctx, id, io.MultiWriter(f, hash)); err != nil {
		return d, err
	}
	n, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return d, err
	}
	if _, err := f.Seek(0, 0); err != nil {
		return d, err
	}
	d = oci.Descriptor{MediaType: oci.MediaTypeImageLayer, Digest: digest.NewDigest(digest.SHA256, hash), Size: n}
	name, _ := blobName(d.Digest)
	return d, write(name, n, f)
}
