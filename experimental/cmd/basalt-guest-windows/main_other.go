//go:build !windows

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "basalt-guest-windows must be cross-compiled with GOOS=windows GOARCH=amd64 CGO_ENABLED=0")
	os.Exit(2)
}
