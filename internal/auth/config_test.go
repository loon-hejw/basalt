package auth

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestSaveLoadAndResolve(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	if err := Save(path, "ghcr.io", Credentials{Username: "u", Password: "p"}); err != nil {
		t.Fatalf("save: %v", err)
	}

	// config-only resolution
	got := Resolve(path, "ghcr.io", Credentials{}, nil)
	if got.Username != "u" || got.Password != "p" {
		t.Errorf("config resolve = %+v, want u/p", got)
	}

	// flag override wins over config
	got = Resolve(path, "ghcr.io", Credentials{Username: "flaguser", Password: "flagpass"}, nil)
	if got.Username != "flaguser" {
		t.Errorf("flag override = %+v, want flaguser", got)
	}

	// env override wins over config when no flags
	env := map[string]string{"BASALT_REGISTRY_USER": "envuser", "BASALT_REGISTRY_PASS": "envpass"}
	got = Resolve(path, "ghcr.io", Credentials{}, env)
	if got.Username != "envuser" {
		t.Errorf("env override = %+v, want envuser", got)
	}

	// unknown registry, no overrides -> anonymous (empty)
	got = Resolve(path, "other.io", Credentials{}, nil)
	if got.Username != "" || got.Password != "" {
		t.Errorf("unknown registry = %+v, want empty", got)
	}
}

func TestRemove(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	_ = Save(path, "ghcr.io", Credentials{Username: "u", Password: "p"})
	if err := Remove(path, "ghcr.io"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	got := Resolve(path, "ghcr.io", Credentials{}, nil)
	if got.Username != "" {
		t.Errorf("after remove = %+v, want empty", got)
	}
}

func TestConcurrentSavesKeepEveryRegistry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	var writers sync.WaitGroup
	for i := 0; i < 12; i++ {
		host := fmt.Sprintf("registry-%d.test", i)
		writers.Add(1)
		go func() {
			defer writers.Done()
			if err := Save(path, host, Credentials{Username: host, Password: "fixture"}); err != nil {
				t.Error(err)
			}
		}()
	}
	writers.Wait()
	config, err := load(path)
	if err != nil || len(config.Auths) != 12 {
		t.Fatalf("found %d credentials, %v", len(config.Auths), err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("credential permissions: %v %v", info, err)
	}
}
