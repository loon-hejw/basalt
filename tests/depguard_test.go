package tests

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func dependenciesInDir(t *testing.T, dir, platform, arch string, cgo string, packages ...string) []string {
	t.Helper()
	args := []string{"list", "-mod=readonly", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}"}
	cmd := exec.Command("go", append(args, packages...)...)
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

func dependencies(t *testing.T, platform, arch string, packages ...string) []string {
	t.Helper()
	return dependenciesInDir(t, "..", platform, arch, "0", packages...)
}

func TestSharedRuntimeDependencyBoundaries(t *testing.T) {
	packages := []string{
		"./internal/image/...", "./internal/procman/...", "./internal/egress/...",
		"./internal/policy/...", "./internal/driver/...", "./internal/ocispec/...",
		"./internal/metering/...", "./internal/sandboxfile/...",
	}
	for _, platform := range []string{"linux", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			t.Run(platform+"/"+arch, func(t *testing.T) {
				for _, dep := range dependencies(t, platform, arch, packages...) {
					for _, upper := range []string{
						"github.com/hejw/basalt/internal/cluster",
						"k8s.io", "sigs.k8s.io/controller-runtime", "github.com/containerd/containerd",
						"github.com/containerd/ttrpc", "github.com/Code-Hex/vz", "go.opentelemetry.io/otel",
						"github.com/lib/pq", "github.com/jackc/pgx", "github.com/modelcontextprotocol/go-sdk",
					} {
						if dep == upper || strings.HasPrefix(dep, upper+"/") {
							t.Errorf("shared runtime imports %s", dep)
						}
					}
				}
			})
		}
	}
}

func TestBinaryDependencyBoundaries(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		for _, role := range []string{"basalt-guest", "basalt-proxy"} {
			t.Run(arch+"/"+role, func(t *testing.T) {
				for _, dep := range dependencies(t, "linux", arch, "./cmd/"+role) {
					for _, module := range []string{
						"github.com/Microsoft/hcsshim", "github.com/aws/aws-sdk-go-v2", "github.com/lib/pq", "github.com/spf13/cobra",
						"github.com/google/go-containerregistry", "github.com/modelcontextprotocol/go-sdk",
						"go.opentelemetry.io/otel", "k8s.io", "github.com/containerd/containerd", "github.com/Code-Hex/vz",
					} {
						if dep == module || strings.HasPrefix(dep, module+"/") {
							t.Errorf("unexpected dependency %s", dep)
						}
					}
				}
			})
		}
	}
}

func TestMainBinaryAndSubmoduleBoundaries(t *testing.T) {
	for _, platform := range []string{"linux", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			t.Run("basalt/"+platform+"/"+arch, func(t *testing.T) {
				for _, dep := range dependencies(t, platform, arch, "./cmd/basalt") {
					for _, forbidden := range []string{
						"k8s.io", "sigs.k8s.io/controller-runtime",
						"github.com/containerd/containerd", "github.com/containerd/ttrpc",
						"github.com/Code-Hex/vz",
					} {
						if dep == forbidden || strings.HasPrefix(dep, forbidden+"/") {
							t.Errorf("cmd/basalt imports %s", dep)
						}
					}
				}
			})
		}
	}
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run("basalt-microvm-oci/linux/"+arch, func(t *testing.T) {
			for _, dep := range dependencies(t, "linux", arch, "./cmd/basalt-microvm-oci") {
				for _, forbidden := range []string{
					"k8s.io", "sigs.k8s.io/controller-runtime",
					"github.com/containerd/containerd", "github.com/containerd/ttrpc",
					"github.com/lib/pq", "github.com/Code-Hex/vz", "go.opentelemetry.io/otel",
				} {
					if dep == forbidden || strings.HasPrefix(dep, forbidden+"/") {
						t.Errorf("cmd/basalt-microvm-oci imports %s", dep)
					}
				}
			}
		})
	}
	submodules := []struct {
		name      string
		dir       string
		platform  string
		arch      string
		cgo       string
		forbidden []string
	}{
		{
			name:      "k8s-controller",
			dir:       "../cmd/basalt-k8s-controller",
			platform:  "linux",
			arch:      "arm64",
			cgo:       "0",
			forbidden: []string{"github.com/Code-Hex/vz", "github.com/containerd/containerd"},
		},
		{
			name:      "containerd-shim",
			dir:       "../cmd/containerd-shim-basalt-v2",
			platform:  "linux",
			arch:      "arm64",
			cgo:       "0",
			forbidden: []string{"k8s.io", "sigs.k8s.io/controller-runtime", "github.com/Code-Hex/vz", "go.opentelemetry.io/otel"},
		},
		{
			name:      "vz-helper",
			dir:       "../cmd/basalt-vz-helper",
			platform:  "darwin",
			arch:      "arm64",
			cgo:       "1",
			forbidden: []string{"k8s.io", "sigs.k8s.io/controller-runtime", "github.com/containerd/containerd"},
		},
		{
			name:      "net-bridge",
			dir:       "../cmd/basalt-net-bridge",
			platform:  "linux",
			arch:      "arm64",
			cgo:       "0",
			forbidden: []string{"github.com/Code-Hex/vz", "github.com/containerd/containerd", "github.com/modelcontextprotocol/go-sdk"},
		},
	}
	for _, sm := range submodules {
		t.Run(sm.name, func(t *testing.T) {
			for _, dep := range dependenciesInDir(t, sm.dir, sm.platform, sm.arch, sm.cgo, ".") {
				for _, forbidden := range sm.forbidden {
					if dep == forbidden || strings.HasPrefix(dep, forbidden+"/") {
						t.Errorf("%s imports %s", sm.name, dep)
					}
				}
			}
		})
	}
}

func TestCoreDependencyBoundaries(t *testing.T) {
	for _, platform := range []string{"linux", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			t.Run(platform+"/"+arch, func(t *testing.T) {
				for _, dep := range dependencies(t, platform, arch, "./internal/core/...") {
					if !strings.HasPrefix(dep, "github.com/hejw/basalt/internal/core/") && !strings.HasPrefix(dep, "golang.org/x/sys/") {
						t.Errorf("unexpected core dependency %s", dep)
					}
				}
			})
		}
	}
}
