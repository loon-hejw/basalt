package session

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/driver"
)

func TestExecReusesQuotaAndRecreatesOnlyWithExclusiveLease(t *testing.T) {
	root := t.TempDir()
	t.Setenv("BASALT_CGROUP_ROOT", root)
	const id = "quota-test"
	w := &Workload{Spec: driver.Spec{CPUs: 0.5, MemoryMiB: 64}}
	if _, err := taskQuota(id, w, false); !errors.Is(err, errMissingQuota) {
		t.Fatal(err)
	}
	if err := prepareQuota(id, w); err != nil {
		t.Fatal(err)
	}
	// A different quota value makes any accidental write during exec visible.
	path := filepath.Join(root, id, "cpu.max")
	if err := os.WriteFile(path, []byte("25000 100000"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := taskQuota(id, w, false)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if got, err := os.ReadFile(path); err != nil || string(got) != "25000 100000" {
		t.Fatalf("exec changed cpu.max: %q, %v", got, err)
	}
}
