package registry

import (
	"archive/tar"
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/hejw/basalt/internal/auth"
	"github.com/hejw/basalt/internal/image"
)

func tarLayer(t *testing.T, files map[string]string) v1.Layer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, content := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(content))})
		_, _ = tw.Write([]byte(content))
	}
	tw.Close()
	l, err := tarball.LayerFromReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func newTestRegistry(t *testing.T) string { return registryWithObserver(t, nil) }

func registryWithObserver(t *testing.T, observe func(*http.Request)) string {
	t.Helper()
	// Exercise anonymous pulls independently of the developer's credential helper.
	configDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", configDir)
	handler := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if observe != nil {
			observe(r)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func TestPullExtractsLayers(t *testing.T) {
	host := newTestRegistry(t)

	img, err := mutate.AppendLayers(empty.Image,
		tarLayer(t, map[string]string{"a.txt": "base\n"}),
		tarLayer(t, map[string]string{"b.txt": "top\n"}),
	)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.ParseReference(host+"/test/img:v1", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatalf("push: %v", err)
	}

	store := image.NewStore(t.TempDir())
	pulled, err := Pull(store, host+"/test/img:v1", "", auth.Credentials{})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(pulled.Layers) != 2 {
		t.Fatalf("got %d layers, want 2", len(pulled.Layers))
	}

	found := map[string]bool{}
	for _, d := range pulled.Layers {
		for _, fn := range []string{"a.txt", "b.txt"} {
			if _, err := os.Stat(filepath.Join(store.LayerPath(d), fn)); err == nil {
				found[fn] = true
			}
		}
	}
	if !found["a.txt"] || !found["b.txt"] {
		t.Errorf("missing extracted files: %+v", found)
	}

	reference, err := image.ParseReference(host + "/test/img:v1")
	if err != nil {
		t.Fatal(err)
	}
	m, err := store.Lookup(reference)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if len(m.Layers) != 2 {
		t.Errorf("manifest layers = %d, want 2", len(m.Layers))
	}
}

func TestPullCapturesConfig(t *testing.T) {
	host := newTestRegistry(t)

	base, err := mutate.AppendLayers(empty.Image, tarLayer(t, map[string]string{"a.txt": "x\n"}))
	if err != nil {
		t.Fatal(err)
	}
	cf, err := base.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cf = cf.DeepCopy()
	cf.Config.Env = []string{"PATH=/usr/local/go/bin:/usr/bin", "FOO=bar"}
	cf.Config.Entrypoint = []string{"/entry"}
	cf.Config.Cmd = []string{"run"}
	cf.Config.WorkingDir = "/src"
	img, err := mutate.ConfigFile(base, cf)
	if err != nil {
		t.Fatal(err)
	}

	ref, err := name.ParseReference(host+"/cfg/img:v1", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatalf("push: %v", err)
	}

	store := image.NewStore(t.TempDir())
	if _, err := Pull(store, host+"/cfg/img:v1", "", auth.Credentials{}); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	reference, err := image.ParseReference(host + "/cfg/img:v1")
	if err != nil {
		t.Fatal(err)
	}
	m, err := store.Lookup(reference)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if len(m.Env) != 2 || m.Env[0] != "PATH=/usr/local/go/bin:/usr/bin" {
		t.Errorf("Env not captured: %+v", m.Env)
	}
	if len(m.Entrypoint) != 1 || m.Entrypoint[0] != "/entry" {
		t.Errorf("Entrypoint not captured: %+v", m.Entrypoint)
	}
	if len(m.Cmd) != 1 || m.Cmd[0] != "run" {
		t.Errorf("Cmd not captured: %+v", m.Cmd)
	}
	if m.WorkingDir != "/src" {
		t.Errorf("WorkingDir not captured: %q", m.WorkingDir)
	}
}

// TestPullThenManifestReadable proves the full pull -> content-addressed-store
// path offline against an in-memory registry: a 2-layer image is pushed,
// Pull extracts it into a temp store, then ReadImageManifest must return 2
// layers and each LayerPath(diffID) dir must exist holding that layer's file.
func TestPullThenManifestReadable(t *testing.T) {
	host := newTestRegistry(t)

	// Each layer carries a distinct file so we can assert per-layer placement.
	img, err := mutate.AppendLayers(empty.Image,
		tarLayer(t, map[string]string{"base.txt": "base\n"}),
		tarLayer(t, map[string]string{"top.txt": "top\n"}),
	)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.ParseReference(host+"/demo/app:v1", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatalf("push: %v", err)
	}

	store := image.NewStore(t.TempDir())
	if _, err := Pull(store, host+"/demo/app:v1", "", auth.Credentials{}); err != nil {
		t.Fatalf("Pull: %v", err)
	}

	reference, err := image.ParseReference(host + "/demo/app:v1")
	if err != nil {
		t.Fatal(err)
	}
	m, err := store.Lookup(reference)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if len(m.Layers) != 2 {
		t.Fatalf("manifest layers = %d, want 2", len(m.Layers))
	}

	// Layers are ordered bottom->top, matching the AppendLayers order above.
	wantFiles := []string{"base.txt", "top.txt"}
	for i, diffID := range m.Layers {
		dir := store.LayerPath(diffID)
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("layer %d (%s) dir missing: %v", i, diffID, err)
		}
		if !info.IsDir() {
			t.Fatalf("layer %d path %s is not a directory", i, dir)
		}
		fp := filepath.Join(dir, wantFiles[i])
		if _, err := os.Stat(fp); err != nil {
			t.Errorf("expected %s in layer %d: %v", wantFiles[i], i, err)
		}
	}
}

func TestCachedLayerSkipsBlobGETForDigestPull(t *testing.T) {
	layer := tarLayer(t, map[string]string{"cached": "ok"})
	blob, err := layer.Digest()
	if err != nil {
		t.Fatal(err)
	}
	var gets atomic.Int32
	host := registryWithObserver(t, func(r *http.Request) {
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/blobs/"+blob.String()) {
			gets.Add(1)
		}
	})
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := name.NewTag(host+"/demo/cache:v1", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err = remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
	store := image.NewStore(t.TempDir())
	if _, err = Pull(store, tag.Name(), "", auth.Credentials{}); err != nil {
		t.Fatal(err)
	}
	if gets.Load() == 0 {
		t.Fatal("cold pull did not read the layer")
	}
	gets.Store(0)
	digest, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	ref := host + "/demo/cache@" + digest.String()
	if _, err = Pull(store, ref, "", auth.Credentials{}); err != nil {
		t.Fatal(err)
	}
	if n := gets.Load(); n != 0 {
		t.Errorf("warm pull fetched the layer %d times", n)
	}
	parsed, err := image.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Lookup(parsed); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureEnforcesLayerLimitsBeforePublishing(t *testing.T) {
	host := newTestRegistry(t)
	layer := tarLayer(t, map[string]string{"dir/file": "ok"})
	diffID, err := layer.DiffID()
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := name.NewTag(host+"/test/limited:v1", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
	store := image.NewStore(t.TempDir())
	ref, err := image.ParseReference(tag.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BASALT_IMAGE_LAYER_MAX_ENTRIES", "1")
	if _, err := Ensure(t.Context(), store, tag.Name()); err == nil || !strings.Contains(err.Error(), "filesystem paths") {
		t.Fatalf("cold pull: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(store.LayerPath(diffID.String()))); err != nil || len(entries) != 0 {
		t.Fatalf("failed layer or staging directory remains: %v, %v", entries, err)
	}
	if _, err := store.Lookup(ref); !errors.Is(err, os.ErrNotExist) || store.HasMetadata(diffID.String()) {
		t.Fatalf("failed pull published metadata or manifest: %v", err)
	}

	t.Setenv("BASALT_IMAGE_LAYER_MAX_ENTRIES", "2")
	if _, err := Ensure(t.Context(), store, tag.Name()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BASALT_IMAGE_LAYER_MAX_ENTRIES", "1")
	if _, err := Ensure(t.Context(), store, tag.Name()); err != nil {
		t.Fatalf("complete cached layer: %v", err)
	}
	// A legacy layer without its index must pass the current limits on hydration.
	index := filepath.Join(store.Root, "layers", "metadata", diffID.Hex+".json")
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	if _, err := Ensure(t.Context(), store, tag.Name()); err == nil || !strings.Contains(err.Error(), "filesystem paths") {
		t.Fatalf("reindex: %v", err)
	}
	if present, err := store.HasLayer(diffID.String()); err != nil || !present || store.HasMetadata(diffID.String()) {
		t.Fatalf("unexpected cache after failed reindex: present=%v, %v", present, err)
	}
}
