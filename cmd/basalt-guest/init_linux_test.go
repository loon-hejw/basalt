package main

import (
	"slices"
	"testing"
)

func TestShutdownMountOrder(t *testing.T) {
	const mounts = `
1 0 0:1 / / rw - ext4 /dev/vda rw
2 1 0:2 / /run/basalt-workload rw - ext4 /dev/vdb ro
3 1 0:3 / /run/basalt-merged rw - overlay overlay rw
4 1 0:4 / /run/basalt-caches/task/npm rw - ext4 /dev/vdc rw
5 1 0:4 / /run/basalt-caches/task rw - ext4 /dev/vdc rw
6 3 0:5 / /run/basalt-merged/home/work\040files rw - tmpfs tmpfs rw
7 1 0:6 / /run/basalt-dependency-cache rw - ext4 /dev/vdc rw
8 1 0:7 / /run/basalt-caches-old rw - tmpfs tmpfs rw
`
	want := []string{mergedImage + "/home/work files", mergedImage, imageMount, guestCacheBase, "/run/basalt-caches/task/npm", "/run/basalt-caches/task"}
	if got := shutdownMounts(mounts); !slices.Equal(got, want) {
		t.Fatalf("shutdown order %v", got)
	}
}
