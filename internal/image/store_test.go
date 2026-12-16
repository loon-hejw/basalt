package image

import (
	"testing"
)

func TestStorePaths(t *testing.T) {
	s := NewStore("/var/lib/basalt")

	if got := s.ImageDir("alpine", "latest"); got != "/var/lib/basalt/images/alpine/latest" {
		t.Errorf("ImageDir = %q", got)
	}
	if got := s.ImageManifestPath("alpine", "latest"); got != "/var/lib/basalt/images/alpine/latest/manifest.json" {
		t.Errorf("ImageManifestPath = %q", got)
	}
	if got := s.LayerPath("sha256:abc123"); got != "/var/lib/basalt/layers/sha256/abc123" {
		t.Errorf("LayerPath = %q", got)
	}
	if got := s.LayerPath("abc123"); got != "/var/lib/basalt/layers/sha256/abc123" {
		t.Errorf("LayerPath bare hex = %q", got)
	}
}

func TestDefaultStoreRoot(t *testing.T) {
	if s := DefaultStore(); s.Root != "/var/lib/basalt" {
		t.Errorf("DefaultStore root = %q, want /var/lib/basalt", s.Root)
	}
}

func TestParseImageRef(t *testing.T) {
	cases := []struct {
		ref, name, tag string
	}{
		{"alpine:latest", "alpine", "latest"},
		{"alpine", "alpine", "latest"},
		{"ubuntu:24.04", "ubuntu", "24.04"},
		{"alpine:", "alpine", "latest"},
	}
	for _, c := range cases {
		ref, err := ParseReference(c.ref)
		if err != nil {
			t.Fatal(err)
		}
		name, tag := ref.Repository, ref.Tag
		if name != c.name || tag != c.tag {
			t.Errorf("ParseImageRef(%q) = (%q,%q), want (%q,%q)", c.ref, name, tag, c.name, c.tag)
		}
	}
}
