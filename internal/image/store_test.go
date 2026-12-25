package image

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/core/storage"
)

func TestStorePathsRefsAndOverlayOptions(t *testing.T) {
	s := NewStore("/var/lib/basalt")
	if s.ImageDir("alpine", "latest") != "/var/lib/basalt/images/alpine/latest" ||
		s.ImageManifestPath("alpine", "latest") != "/var/lib/basalt/images/alpine/latest/manifest.json" ||
		s.LayerPath("sha256:abc123") != "/var/lib/basalt/layers/sha256/abc123" ||
		s.LayerPath("abc123") != "/var/lib/basalt/layers/sha256/abc123" ||
		DefaultStore().Root != "/var/lib/basalt" {
		t.Fatal("store path mismatch")
	}
	for _, c := range []struct{ ref, name, tag string }{
		{"alpine:latest", "alpine", "latest"}, {"alpine", "alpine", "latest"},
		{"ubuntu:24.04", "ubuntu", "24.04"}, {"alpine:", "alpine", "latest"},
	} {
		ref, err := ParseReference(c.ref)
		must(t, err)
		if ref.Repository != c.name || ref.Tag != c.tag {
			t.Errorf("ParseReference(%q) = (%q,%q), want (%q,%q)", c.ref, ref.Repository, ref.Tag, c.name, c.tag)
		}
	}
	if got := buildOverlayOptions([]string{"/img/top", "/img/base"}, "/c/upper", "/c/work"); got != "lowerdir=/img/top:/img/base,upperdir=/c/upper,workdir=/c/work" {
		t.Errorf("buildOverlayOptions = %q", got)
	}
	if got := buildOverlayOptions([]string{"/img/layer"}, "/c/upper", "/c/work"); got != "lowerdir=/img/layer,upperdir=/c/upper,workdir=/c/work" {
		t.Errorf("buildOverlayOptions single = %q", got)
	}
}

func TestManifestCRUDAndLegacyReferences(t *testing.T) {
	s := NewStore(t.TempDir())
	m := ImageManifest{
		Name: "golang", Tag: "alpine", Registry: "docker.io", Platform: "linux/arm64",
		Env: []string{"PATH=/usr/local/go/bin:/usr/bin", "GOLANG_VERSION=1.22"}, Entrypoint: []string{"/entrypoint.sh"},
		Cmd: []string{"/bin/sh"}, WorkingDir: "/go", Layers: []string{"sha256:aaa", "sha256:bbb"},
		PulledAt: time.Now().UTC().Truncate(time.Second),
	}
	must(t, s.WriteImageManifest(m))
	got, err := s.ReadImageManifest("golang", "alpine")
	must(t, err)
	if got.Registry != "docker.io" || len(got.Layers) != 2 || got.Layers[1] != "sha256:bbb" || len(got.Env) != 2 || got.Env[0] != "PATH=/usr/local/go/bin:/usr/bin" || len(got.Entrypoint) != 1 || got.Cmd[0] != "/bin/sh" || got.WorkingDir != "/go" {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
	must(t, s.WriteImageManifest(ImageManifest{Name: "b", Tag: "2", Layers: []string{"sha256:y"}}))
	if imgs, err := s.ListImages(); err != nil || len(imgs) != 2 {
		t.Fatalf("ListImages = %v (%v)", imgs, err)
	}
	must(t, s.RemoveImage("golang", "alpine"))
	if imgs, _ := s.ListImages(); len(imgs) != 1 {
		t.Errorf("after remove len = %d", len(imgs))
	}
	if s.RemoveImage("golang", "alpine") == nil {
		t.Error("expected error removing missing image")
	}

	s2 := NewStore(t.TempDir())
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, pair := range []struct{ raw, name, tag string }{
		{"localhost:5000/team/app", "localhost", "5000/team/app"},
		{"team/app@" + digest, "team/app@sha256", strings.TrimPrefix(digest, "sha256:")},
	} {
		ref, err := ParseReference(pair.raw)
		must(t, err)
		legacy := ImageManifest{Name: pair.name, Tag: pair.tag, Layers: []string{"old"}}
		must(t, storage.WriteJSON(s2.ImageManifestPath(legacy.Name, legacy.Tag), legacy, 0755, 0644))
		if m, err := s2.Lookup(ref); err != nil || m.Name != ref.Repository || m.Digest != ref.Digest {
			t.Fatalf("legacy lookup: %+v %v", m, err)
		}
		must(t, s2.WriteImageManifest(ImageManifest{Name: ref.Repository, Tag: ref.Tag, Digest: ref.Digest, Layers: []string{"new"}}))
		if images, err := s2.ListImages(); err != nil || len(images) != 1 || images[0].Layers[0] != "new" {
			t.Fatalf("list: %+v %v", images, err)
		}
		must(t, s2.RemoveReference(ref))
		if _, err = s2.Lookup(ref); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("removed image: %v", err)
		}
	}
}

func TestPruneLayersAndLocking(t *testing.T) {
	writeLayer := func(s *Store, hex string, data []byte) {
		dir := s.LayerPath(hex)
		must(t, os.MkdirAll(dir, 0755))
		must(t, os.WriteFile(filepath.Join(dir, "file"), data, 0644))
	}
	s := NewStore(t.TempDir())
	if rem, freed, err := s.PruneLayers(); err != nil || len(rem) != 0 || freed != 0 {
		t.Fatalf("empty prune: %v %d %v", rem, freed, err)
	}
	for k, v := range map[string]string{"shared": "shared-data", "uniqA": "a", "uniqB": "bb", "orphan": "orphan-bytes"} {
		writeLayer(s, k, []byte(v))
	}
	must(t, s.WriteImageManifest(ImageManifest{Name: "a", Tag: "latest", Layers: []string{"sha256:shared", "sha256:uniqA"}}))
	must(t, s.WriteImageManifest(ImageManifest{Name: "b", Tag: "latest", Layers: []string{"sha256:shared", "sha256:uniqB"}}))
	must(t, s.RemoveImage("b", "latest"))
	removed, freed, err := s.PruneLayers()
	must(t, err)
	got := map[string]bool{}
	for _, r := range removed {
		got[r] = true
	}
	if !got["uniqB"] || !got["orphan"] || got["shared"] || got["uniqA"] || freed <= 0 {
		t.Fatalf("removed=%v freed=%d", removed, freed)
	}
	if _, err := os.Stat(s.LayerPath("shared")); err != nil {
		t.Errorf("shared missing: %v", err)
	}
	if _, err := os.Stat(s.LayerPath("uniqB")); !os.IsNotExist(err) {
		t.Errorf("uniqB still exists: %v", err)
	}

	s2 := NewStore(t.TempDir())
	lock, err := s2.LockLayers(true)
	must(t, err)
	defer lock.Close()
	writeLayer(s2, "pending", nil)
	writeLayer(s2, ".tmp-active", nil)
	done := make(chan error, 1)
	go func() { _, _, err := s2.PruneLayers(); done <- err }()
	must(t, s2.WriteImageManifest(ImageManifest{Name: "demo", Tag: "latest", Layers: []string{"sha256:pending"}}))
	must(t, lock.Close())
	must(t, <-done)
	for _, name := range []string{"pending", ".tmp-active"} {
		if _, err := os.Stat(s2.LayerPath(name)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCachePruneHonorsManifestAndTaskLifetime(t *testing.T) {
	s := NewStore(t.TempDir())
	id := storeTestLayer(t, s, tarEntry{"restricted", "", tar.TypeDir, 0, 0, 0}, tarEntry{"restricted/marker", "", tar.TypeReg, 0444, 0, 0})
	m := ImageManifest{Name: "demo", Tag: "v1", Layers: []string{id}}
	must(t, s.WriteImageManifest(m))
	v, err := s.View(t.Context(), m)
	must(t, err)
	root, err := s.MaterializeRoot(t.Context(), v)
	must(t, err)
	task := filepath.Join(t.TempDir(), "task.json")
	must(t, storage.WriteJSON(task, map[string]any{"workload": map[string]string{"image_root": root}}, 0700, 0600))
	must(t, s.BindRoot(task))
	must(t, os.WriteFile(filepath.Join(s.Root, "image-pins", ".write-interrupted"), []byte("{"), 0600))
	pinDir := filepath.Join(s.Root, "image-pins", "unrelated-directory")
	must(t, os.Mkdir(pinDir, 0700))
	drive := filepath.Join(s.Root, "vm-images", v.Key+"."+v.Key+".ext4")
	must(t, os.Mkdir(filepath.Dir(drive), 0700))
	must(t, os.WriteFile(drive, []byte("disk"), 0400))

	prune := func() { t.Helper(); _, _, err := s.PruneLayers(); must(t, err) }
	exists := func(p string, want bool) {
		t.Helper()
		_, err := os.Stat(p)
		if want && err != nil || !want && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s present=%v, err=%v", p, want, err)
		}
	}
	prune()
	exists(root, true)
	exists(drive, true)
	must(t, s.RemoveImage(m.Name, m.Tag))
	must(t, os.Chmod(filepath.Join(s.LayerPath(id), "restricted"), 0000))
	prune()
	exists(s.LayerPath(id), false)
	exists(root, true)
	exists(drive, false)
	must(t, os.Remove(task))
	prune()
	exists(root, false)
	exists(pinDir, true)
	prune()
}

func TestArchiveRoundtripRetainsOCIConfigAndLayers(t *testing.T) {
	src := NewStore(t.TempDir())
	id := storeTestLayer(t, src, tarEntry{"hello", "ok", tar.TypeReg, 0750, 15, 24})
	m := ImageManifest{Name: "sample", Tag: "one", Platform: "linux/arm64", Layers: []string{id}, RawConfig: []byte(`{"os":"linux","architecture":"arm64","config":{"User":"15:24","WorkingDir":"/work","Cmd":["/hello"],"Labels":{"org.example":"sample"}}}`)}
	must(t, src.WriteImageManifest(m))
	var data bytes.Buffer
	must(t, src.SaveArchive(t.Context(), "sample:one", &data))

	dst := NewStore(t.TempDir())
	record, err := dst.LoadArchive(context.Background(), bytes.NewReader(data.Bytes()), "restored:one", "linux/arm64")
	must(t, err)
	if record.WorkingDir != "/work" || len(record.Cmd) != 1 || record.Cmd[0] != "/hello" {
		t.Fatal(record)
	}
	var cfg struct{ Config struct { User string; Labels map[string]string } }
	if err := json.Unmarshal(record.RawConfig, &cfg); err != nil || cfg.Config.User != "15:24" || cfg.Config.Labels["org.example"] != "sample" {
		t.Fatal(cfg, err)
	}
	view, err := dst.View(t.Context(), record)
	must(t, err)
	file := view.Files["hello"]
	if file.UID != 15 || file.GID != 24 || file.Mode != 0750 {
		t.Fatal(file)
	}
	f, err := file.OpenRegular()
	must(t, err)
	defer f.Close()
	if s, err := io.ReadAll(f); err != nil || string(s) != "ok" {
		t.Fatal(string(s), err)
	}
	corrupt := bytes.Clone(data.Bytes())
	pos := bytes.Index(corrupt, []byte("ok"))
	if pos < 0 {
		t.Fatal("missing layer payload")
	}
	corrupt[pos] ^= 1
	if _, err = dst.LoadArchive(t.Context(), bytes.NewReader(corrupt), "bad:one", "linux/arm64"); err == nil {
		t.Fatal("published a corrupt blob")
	}
	if _, err = os.Stat(filepath.Join(dst.Root, "images", "bad")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
