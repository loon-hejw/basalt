//go:build ignore

// Materialize a cached OCI image with the same guest format as the microVM driver.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/hejw/basalt/internal/image"
	"github.com/hejw/basalt/internal/image/ext4"
)

func prepare(args []string) (string, error) {
	if len(args) != 3 {
		return "", fmt.Errorf("usage: go run sandbox/tests/macos-vz-image.go STORE IMAGE TAG")
	}
	store := image.NewStore(args[0])
	lock, err := store.LockLayers(true)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	manifest, err := store.ReadImageManifest(args[1], args[2])
	if err != nil {
		return "", err
	}
	return ext4.Materialize(context.Background(), store, manifest, "macos-vz-evaluation")
}

func main() {
	path, err := prepare(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(path)
}
