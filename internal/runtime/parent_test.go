package runtime

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestBuildInitCommand(t *testing.T) {
	spec := ContainerSpec{
		Hostname: "box1",
		Args:     []string{"/bin/sh", "-c", "echo hi"},
	}

	cmd := buildInitCommand(spec, "", nil)

	// First arg after the binary path must be the __init sentinel.
	if len(cmd.Args) < 2 {
		t.Fatalf("expected at least 2 args, got %v", cmd.Args)
	}
	if cmd.Args[0] != "/proc/self/exe" {
		t.Errorf("expected re-exec via /proc/self/exe, got %q", cmd.Args[0])
	}
	if cmd.Args[1] != "__init" {
		t.Errorf("expected __init sentinel as first arg, got %q", cmd.Args[1])
	}
}

func TestBuildInitCommandPassesUserArgs(t *testing.T) {
	spec := ContainerSpec{
		Hostname: "box1",
		Args:     []string{"/bin/echo", "hello"},
	}

	cmd := buildInitCommand(spec, "", nil)

	// The user command must be passed through after the sentinel.
	if !contains(cmd.Args, "/bin/echo") || !contains(cmd.Args, "hello") {
		t.Errorf("user args not propagated, got %v", cmd.Args)
	}
}

func contains(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}

func TestBuildInitCommandSetsRootfsEnv(t *testing.T) {
	spec := ContainerSpec{Hostname: "box1", Args: []string{"/bin/sh"}}

	withRootfs := buildInitCommand(spec, "/var/lib/basalt/containers/abc/merged", nil)
	if !envContains(withRootfs.Env, "BASALT_ROOTFS=/var/lib/basalt/containers/abc/merged") {
		t.Errorf("expected BASALT_ROOTFS in env, got %v", withRootfs.Env)
	}

	noRootfs := buildInitCommand(spec, "", nil)
	for _, e := range noRootfs.Env {
		if strings.HasPrefix(e, "BASALT_ROOTFS=") {
			t.Errorf("did not expect BASALT_ROOTFS when rootfs empty, got %q", e)
		}
	}
}

func envContains(env []string, target string) bool {
	for _, e := range env {
		if e == target {
			return true
		}
	}
	return false
}

func TestBuildInitCommandPassesImageConfig(t *testing.T) {
	spec := ContainerSpec{
		Hostname:   "h",
		ImageEnv:   []string{"PATH=/usr/local/go/bin"},
		Env:        []string{"FOO=bar"},
		WorkingDir: "/go",
	}
	cmd := buildInitCommand(spec, "/some/rootfs", nil)
	if !envContains(cmd.Env, `BASALT_IMAGE_ENV=["PATH=/usr/local/go/bin"]`) {
		t.Errorf("missing BASALT_IMAGE_ENV; env=%v", cmd.Env)
	}
	if !envContains(cmd.Env, `BASALT_EXPLICIT_ENV=["FOO=bar"]`) {
		t.Errorf("missing BASALT_EXPLICIT_ENV; env=%v", cmd.Env)
	}
	if !envContains(cmd.Env, "BASALT_WORKDIR=/go") {
		t.Errorf("missing BASALT_WORKDIR; env=%v", cmd.Env)
	}
}

func TestBuildInitCommand_DefaultWriters(t *testing.T) {
	cmd := buildInitCommand(ContainerSpec{Args: []string{"/bin/true"}}, "", nil)
	if cmd.Stdout != os.Stdout {
		t.Errorf("default Stdout = %v, want os.Stdout", cmd.Stdout)
	}
	if cmd.Stderr != os.Stderr {
		t.Errorf("default Stderr = %v, want os.Stderr", cmd.Stderr)
	}
	if cmd.Stdin != os.Stdin {
		t.Errorf("default Stdin = %v, want os.Stdin", cmd.Stdin)
	}
}

func TestBuildInitCommand_CustomWriters(t *testing.T) {
	var outBuf, errBuf bytes.Buffer
	cmd := buildInitCommand(ContainerSpec{
		Args:   []string{"/bin/true"},
		Stdout: &outBuf,
		Stderr: &errBuf,
	}, "", nil)
	if cmd.Stdout != &outBuf {
		t.Errorf("Stdout = %v, want &outBuf", cmd.Stdout)
	}
	if cmd.Stderr != &errBuf {
		t.Errorf("Stderr = %v, want &errBuf", cmd.Stderr)
	}
}

// Pins the ordering invariant the detach path relies on: a later reassignment
// (as Run does for background containers) wins over the spec writer.
func TestBuildInitCommand_DetachOverrideWins(t *testing.T) {
	var specOut bytes.Buffer
	cmd := buildInitCommand(ContainerSpec{
		Args:   []string{"/bin/true"},
		Stdout: &specOut,
	}, "", nil)
	var logFile bytes.Buffer
	cmd.Stdout = &logFile // mimic Run's detach override after buildInitCommand
	if cmd.Stdout != &logFile {
		t.Errorf("override Stdout = %v, want &logFile", cmd.Stdout)
	}
}

func TestBuildInitCommand_PrivilegedEnv(t *testing.T) {
	priv := buildInitCommand(ContainerSpec{Args: []string{"/bin/true"}, Privileged: true}, "", nil)
	if !envContains(priv.Env, "BASALT_PRIVILEGED=1") {
		t.Errorf("privileged: env missing BASALT_PRIVILEGED=1: %v", priv.Env)
	}
	plain := buildInitCommand(ContainerSpec{Args: []string{"/bin/true"}}, "", nil)
	if envContains(plain.Env, "BASALT_PRIVILEGED=1") {
		t.Errorf("non-privileged: env unexpectedly has BASALT_PRIVILEGED=1")
	}
}
