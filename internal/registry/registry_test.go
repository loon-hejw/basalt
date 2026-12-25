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

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func tarLayer(t *testing.T, files map[string]string) v1.Layer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for fn, content := range files {
		_ = tw.WriteHeader(&tar.Header{Name: fn, Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(content))})
		_, _ = tw.Write([]byte(content))
	}
	tw.Close()
	l, err := tarball.LayerFromReader(&buf)
	must(t, err)
	return l
}

func registryWithObserver(t *testing.T, observe func(*http.Request)) string {
	t.Helper()
	cfgDir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte("{}\n"), 0600))
	t.Setenv("DOCKER_CONFIG", cfgDir)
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

func pushImage(t *testing.T, rawRef string, img v1.Image) {
	t.Helper()
	ref, err := name.ParseReference(rawRef, name.Insecure)
	must(t, err)
	must(t, remote.Write(ref, img))
}

func TestPullExtractsLayersAndManifest(t *testing.T) {
	host := registryWithObserver(t, nil)
	img, err := mutate.AppendLayers(empty.Image,
		tarLayer(t, map[string]string{"base.txt": "base\n"}),
		tarLayer(t, map[string]string{"top.txt": "top\n"}),
	)
	must(t, err)
	pushImage(t, host+"/demo/app:v1", img)

	store := image.NewStore(t.TempDir())
	pulled, err := Pull(store, host+"/demo/app:v1", "", auth.Credentials{})
	must(t, err)
	if len(pulled.Layers) != 2 {
		t.Fatalf("got %d layers, want 2", len(pulled.Layers))
	}
	ref, err := image.ParseReference(host + "/demo/app:v1")
	must(t, err)
	m, err := store.Lookup(ref)
	must(t, err)
	if len(m.Layers) != 2 {
		t.Fatalf("manifest layers = %d, want 2", len(m.Layers))
	}
	for i, want := range []string{"base.txt", "top.txt"} {
		dir := store.LayerPath(m.Layers[i])
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("layer %d dir missing: %v", i, err)
		}
		if _, err := os.Stat(filepath.Join(dir, want)); err != nil {
			t.Errorf("expected %s in layer %d: %v", want, i, err)
		}
	}
}

func TestPullCapturesConfig(t *testing.T) {
	host := registryWithObserver(t, nil)
	base, err := mutate.AppendLayers(empty.Image, tarLayer(t, map[string]string{"a.txt": "x\n"}))
	must(t, err)
	cf, err := base.ConfigFile()
	must(t, err)
	cf = cf.DeepCopy()
	cf.Config.Env, cf.Config.Entrypoint, cf.Config.Cmd, cf.Config.WorkingDir = []string{"PATH=/usr/local/go/bin:/usr/bin", "FOO=bar"}, []string{"/entry"}, []string{"run"}, "/src"
	img, err := mutate.ConfigFile(base, cf)
	must(t, err)
	pushImage(t, host+"/cfg/img:v1", img)

	store := image.NewStore(t.TempDir())
	_, err = Pull(store, host+"/cfg/img:v1", "", auth.Credentials{})
	must(t, err)
	ref, err := image.ParseReference(host + "/cfg/img:v1")
	must(t, err)
	m, err := store.Lookup(ref)
	must(t, err)
	if len(m.Env) != 2 || m.Env[0] != "PATH=/usr/local/go/bin:/usr/bin" || len(m.Entrypoint) != 1 || m.Entrypoint[0] != "/entry" || len(m.Cmd) != 1 || m.Cmd[0] != "run" || m.WorkingDir != "/src" {
		t.Fatalf("config not captured: %+v", m)
	}
}

func TestCachedLayerSkipsBlobGETForDigestPull(t *testing.T) {
	layer := tarLayer(t, map[string]string{"cached": "ok"})
	blob, err := layer.Digest()
	must(t, err)
	var gets atomic.Int32
	host := registryWithObserver(t, func(r *http.Request) {
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/blobs/"+blob.String()) {
			gets.Add(1)
		}
	})
	img, err := mutate.AppendLayers(empty.Image, layer)
	must(t, err)
	pushImage(t, host+"/demo/cache:v1", img)

	store := image.NewStore(t.TempDir())
	_, err = Pull(store, host+"/demo/cache:v1", "", auth.Credentials{})
	must(t, err)
	if gets.Load() == 0 {
		t.Fatal("cold pull did not read the layer")
	}
	gets.Store(0)
	digest, err := img.Digest()
	must(t, err)
	ref := host + "/demo/cache@" + digest.String()
	_, err = Pull(store, ref, "", auth.Credentials{})
	must(t, err)
	if n := gets.Load(); n != 0 {
		t.Errorf("warm pull fetched layer %d times", n)
	}
	parsed, err := image.ParseReference(ref)
	must(t, err)
	_, err = store.Lookup(parsed)
	must(t, err)
}

func TestEnsureEnforcesLayerLimitsBeforePublishing(t *testing.T) {
	host := registryWithObserver(t, nil)
	layer := tarLayer(t, map[string]string{"dir/file": "ok"})
	diffID, err := layer.DiffID()
	must(t, err)
	img, err := mutate.AppendLayers(empty.Image, layer)
	must(t, err)
	rawRef := host + "/test/limited:v1"
	pushImage(t, rawRef, img)

	store := image.NewStore(t.TempDir())
	ref, err := image.ParseReference(rawRef)
	must(t, err)
	t.Setenv("BASALT_IMAGE_LAYER_MAX_ENTRIES", "1")
	if _, err := Ensure(t.Context(), store, rawRef); err == nil || !strings.Contains(err.Error(), "filesystem paths") {
		t.Fatalf("cold pull: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(store.LayerPath(diffID.String()))); err != nil || len(entries) != 0 {
		t.Fatalf("staging remains: %v, %v", entries, err)
	}
	if _, err := store.Lookup(ref); !errors.Is(err, os.ErrNotExist) || store.HasMetadata(diffID.String()) {
		t.Fatalf("failed pull published metadata or manifest: %v", err)
	}
	t.Setenv("BASALT_IMAGE_LAYER_MAX_ENTRIES", "2")
	_, err = Ensure(t.Context(), store, rawRef)
	must(t, err)
	t.Setenv("BASALT_IMAGE_LAYER_MAX_ENTRIES", "1")
	_, err = Ensure(t.Context(), store, rawRef)
	must(t, err)
	must(t, os.Remove(filepath.Join(store.Root, "layers", "metadata", diffID.Hex+".json")))
	if _, err := Ensure(t.Context(), store, rawRef); err == nil || !strings.Contains(err.Error(), "filesystem paths") {
		t.Fatalf("reindex: %v", err)
	}
	if present, err := store.HasLayer(diffID.String()); err != nil || !present || store.HasMetadata(diffID.String()) {
		t.Fatalf("unexpected cache after failed reindex: present=%v, %v", present, err)
	}
}
