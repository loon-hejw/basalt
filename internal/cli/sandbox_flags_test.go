package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/local"
)

func TestSandboxFlagsBeforeOpeningBackend(t *testing.T) {
	for _, args := range [][]string{{"--bogus"}, {"run", "--bogus"}, {"--driver", "microvm", "--bogus"}} {
		var diagnostics bytes.Buffer
		opts := local.Options{VMConfig: filepath.Join(t.TempDir(), "missing.json")}
		err := sandboxDispatch(t.Context(), args, opts, driver.JobIO{Stderr: &diagnostics})
		if err == nil || !strings.Contains(err.Error(), "bogus") {
			t.Fatalf("%v: %v", args, err)
		}
		if args[0] == "run" && !strings.Contains(diagnostics.String(), "bogus") {
			t.Fatalf("missing diagnostic in command stderr: %q", diagnostics.String())
		}
	}
}

func TestSandboxStartWithOneFlag(t *testing.T) {
	for _, flag := range []string{"-h", "--help", "--storage=nfs", "--network=egress"} {
		var out bytes.Buffer
		err := sandboxDispatch(t.Context(), []string{"--driver", "microvm", "start", flag}, local.Options{VMConfig: filepath.Join(t.TempDir(), "missing")}, driver.JobIO{Stderr: &out})
		if flag == "-h" || flag == "--help" {
			if err != nil || !strings.Contains(out.String(), "-network") {
				t.Fatal(flag, out.String(), err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "one task ID") {
			t.Fatal(flag, err)
		}
	}
}
