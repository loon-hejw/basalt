package cachemount

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFormattedDiskFitsCacheMounts(t *testing.T) {
	if os.Getenv("BASALT_TEST_CACHE_MOUNT") == "" {
		t.Skip("requires a configured host cache filesystem")
	}
	var mounts []Mount
	for _, tool := range []string{"pip", "npm", "gomod"} {
		mounts = append(mounts, Mount{Tool: tool, Mode: "locked"})
		t.Run(tool, func(t *testing.T) {
			if len(mounts) == 1 {
				t.Setenv("BASALT_CACHE_ENTRY_BYTES", "134217728")
			}
			if len(mounts) == 3 {
				t.Setenv("BASALT_CACHE_TENANT_BYTES", "2147483648")
			}
			p, err := Plan(mounts)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			tree := filepath.Join(dir, "tree")
			if err := os.Mkdir(tree, 0700); err != nil {
				t.Fatal(err)
			}
			cleanup, err := mountScratch(t.Context(), dir, tree, p)
			if err != nil {
				t.Fatalf("%d mounts: %v", len(mounts), err)
			}
			if err := cleanup(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
