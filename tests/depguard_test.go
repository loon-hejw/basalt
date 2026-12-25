package tests

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

type depRule struct {
	name, dir, cgo    string
	platforms, arches []string
	pkgs, forbidden   []string
}

func dependenciesInDir(t *testing.T, dir, platform, arch, cgo string, packages ...string) []string {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list", "-mod=readonly", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}"}, packages...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS="+platform, "GOARCH="+arch, "CGO_ENABLED="+cgo)
	out, err := cmd.Output()
	if err != nil {
		if failure, ok := err.(*exec.ExitError); ok {
			t.Log(string(failure.Stderr))
		}
		t.Fatalf("go list %v in %s: %v", packages, dir, err)
	}
	return strings.Fields(string(out))
}

func checkForbidden(t *testing.T, rules []depRule) {
	t.Helper()
	for _, r := range rules {
		dir, cgo := r.dir, r.cgo
		if dir == "" {
			dir = ".."
		}
		if cgo == "" {
			cgo = "0"
		}
		for _, p := range r.platforms {
			for _, a := range r.arches {
				sub := p + "/" + a
				if r.name != "" {
					sub = r.name + "/" + sub
				}
				t.Run(sub, func(t *testing.T) {
					for _, dep := range dependenciesInDir(t, dir, p, a, cgo, r.pkgs...) {
						for _, bad := range r.forbidden {
							if dep == bad || strings.HasPrefix(dep, bad+"/") {
								t.Errorf("%s imports forbidden dependency %s", sub, dep)
							}
						}
					}
				})
			}
		}
	}
}

var allOS, allArch = []string{"linux", "darwin"}, []string{"amd64", "arm64"}

func TestSharedRuntimeDependencyBoundaries(t *testing.T) {
	checkForbidden(t, []depRule{{
		platforms: allOS, arches: allArch,
		pkgs: []string{
			"./internal/image/...", "./internal/procman/...", "./internal/egress/...",
			"./internal/policy/...", "./internal/driver/...", "./internal/ocispec/...",
			"./internal/metering/...", "./internal/sandboxfile/...",
		},
		forbidden: []string{
			"github.com/hejw/basalt/internal/cluster", "k8s.io", "sigs.k8s.io/controller-runtime",
			"github.com/containerd/containerd", "github.com/containerd/ttrpc", "github.com/Code-Hex/vz",
			"go.opentelemetry.io/otel", "github.com/lib/pq", "github.com/jackc/pgx", "github.com/modelcontextprotocol/go-sdk",
		},
	}})
}

func TestBinaryDependencyBoundaries(t *testing.T) {
	forbidden := []string{
		"github.com/Microsoft/hcsshim", "github.com/aws/aws-sdk-go-v2", "github.com/lib/pq", "github.com/spf13/cobra",
		"github.com/google/go-containerregistry", "github.com/modelcontextprotocol/go-sdk",
		"go.opentelemetry.io/otel", "k8s.io", "github.com/containerd/containerd", "github.com/Code-Hex/vz",
	}
	checkForbidden(t, []depRule{
		{name: "basalt-guest", platforms: []string{"linux"}, arches: allArch, pkgs: []string{"./cmd/basalt-guest"}, forbidden: forbidden},
		{name: "basalt-proxy", platforms: []string{"linux"}, arches: allArch, pkgs: []string{"./cmd/basalt-proxy"}, forbidden: forbidden},
	})
}

func TestMainBinaryAndSubmoduleBoundaries(t *testing.T) {
	mainForbidden := []string{"k8s.io", "sigs.k8s.io/controller-runtime", "github.com/containerd/containerd", "github.com/containerd/ttrpc", "github.com/Code-Hex/vz"}
	checkForbidden(t, []depRule{
		{name: "basalt", platforms: allOS, arches: allArch, pkgs: []string{"./cmd/basalt"}, forbidden: mainForbidden},
		{name: "basalt-sandbox", platforms: allOS, arches: allArch, pkgs: []string{"./cmd/basalt-sandbox"}, forbidden: mainForbidden},
		{name: "basalt-ci", platforms: allOS, arches: allArch, pkgs: []string{"./cmd/basalt-ci"}, forbidden: mainForbidden},
		{name: "basalt-microvm-oci", platforms: []string{"linux"}, arches: allArch, pkgs: []string{"./cmd/basalt-microvm-oci"}, forbidden: []string{"k8s.io", "sigs.k8s.io/controller-runtime", "github.com/containerd/containerd", "github.com/containerd/ttrpc", "github.com/lib/pq", "github.com/Code-Hex/vz", "go.opentelemetry.io/otel"}},
		{name: "k8s-controller", dir: "../cmd/basalt-k8s-controller", platforms: []string{"linux"}, arches: []string{"arm64"}, pkgs: []string{"."}, forbidden: []string{"github.com/Code-Hex/vz", "github.com/containerd/containerd"}},
		{name: "containerd-shim", dir: "../cmd/containerd-shim-basalt-v2", platforms: []string{"linux"}, arches: []string{"arm64"}, pkgs: []string{"."}, forbidden: []string{"k8s.io", "sigs.k8s.io/controller-runtime", "github.com/Code-Hex/vz", "go.opentelemetry.io/otel"}},
		{name: "vz-helper", dir: "../cmd/basalt-vz-helper", cgo: "1", platforms: []string{"darwin"}, arches: []string{"arm64"}, pkgs: []string{"."}, forbidden: []string{"k8s.io", "sigs.k8s.io/controller-runtime", "github.com/containerd/containerd"}},
		{name: "slb", dir: "../cmd/basalt-net-bridge", platforms: []string{"linux"}, arches: []string{"arm64"}, pkgs: []string{"."}, forbidden: []string{"github.com/Code-Hex/vz", "github.com/containerd/containerd", "github.com/modelcontextprotocol/go-sdk"}},
	})
}

func TestCoreDependencyBoundaries(t *testing.T) {
	for _, p := range allOS {
		for _, a := range allArch {
			t.Run(p+"/"+a, func(t *testing.T) {
				for _, dep := range dependenciesInDir(t, "..", p, a, "0", "./internal/core/...") {
					if !strings.HasPrefix(dep, "github.com/hejw/basalt/internal/core/") && !strings.HasPrefix(dep, "golang.org/x/sys/") {
						t.Errorf("unexpected core dependency %s", dep)
					}
				}
			})
		}
	}
}
