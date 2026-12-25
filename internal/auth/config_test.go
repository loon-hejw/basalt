package auth

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestSaveLoadResolveAndRemove(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := Save(path, "ghcr.io", Credentials{Username: "u", Password: "p"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, reg string
		override  Credentials
		env       map[string]string
		want      Credentials
	}{
		{"config", "ghcr.io", Credentials{}, nil, Credentials{"u", "p"}},
		{"flag", "ghcr.io", Credentials{"flaguser", "flagpass"}, nil, Credentials{"flaguser", "flagpass"}},
		{"env", "ghcr.io", Credentials{}, map[string]string{"BASALT_REGISTRY_USER": "envuser", "BASALT_REGISTRY_PASS": "envpass"}, Credentials{"envuser", "envpass"}},
		{"unknown", "other.io", Credentials{}, nil, Credentials{}},
	} {
		if got := Resolve(path, tc.reg, tc.override, tc.env); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if err := Remove(path, "ghcr.io"); err != nil {
		t.Fatal(err)
	}
	if got := Resolve(path, "ghcr.io", Credentials{}, nil); !got.IsEmpty() {
		t.Errorf("after remove = %+v, want empty", got)
	}
}

func TestConcurrentSavesKeepEveryRegistry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	var wg sync.WaitGroup
	for i := range 12 {
		host := fmt.Sprintf("registry-%d.test", i)
		wg.Go(func() {
			if err := Save(path, host, Credentials{host, "fixture"}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if cfg, err := load(path); err != nil || len(cfg.Auths) != 12 {
		t.Fatalf("found %d credentials, %v", len(cfg.Auths), err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("credential permissions: %v %v", info, err)
	}
}
