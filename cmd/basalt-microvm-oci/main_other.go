//go:build !linux

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "basalt-microvm-oci requires Linux KVM")
	os.Exit(1)
}
