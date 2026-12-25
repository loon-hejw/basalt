package runtime

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/core/id"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestBuildInitCommand(t *testing.T) {
	cmd := buildInitCommand(ContainerSpec{Hostname: "box1", Args: []string{"/bin/echo", "hello"}}, "", nil)
	if len(cmd.Args) < 4 || cmd.Args[0] != "/proc/self/exe" || cmd.Args[1] != "__init" || !slices.Contains(cmd.Args, "/bin/echo") || !slices.Contains(cmd.Args, "hello") {
		t.Fatalf("unexpected args: %v", cmd.Args)
	}
	if cmd.Stdout != os.Stdout || cmd.Stderr != os.Stderr || cmd.Stdin != os.Stdin {
		t.Errorf("default stdio mismatch")
	}
	for _, e := range cmd.Env {
		if strings.HasPrefix(e, "BASALT_ROOTFS=") || e == "BASALT_PRIVILEGED=1" {
			t.Errorf("unexpected env %q", e)
		}
	}

	var outBuf, errBuf, logFile bytes.Buffer
	full := buildInitCommand(ContainerSpec{
		Hostname: "h", ImageEnv: []string{"PATH=/usr/local/go/bin"}, Env: []string{"FOO=bar"},
		WorkingDir: "/go", Args: []string{"/bin/true"}, Stdout: &outBuf, Stderr: &errBuf, Privileged: true,
	}, "/some/rootfs", nil)
	for _, want := range []string{
		"BASALT_ROOTFS=/some/rootfs",
		`BASALT_IMAGE_ENV=["PATH=/usr/local/go/bin"]`,
		`BASALT_EXPLICIT_ENV=["FOO=bar"]`,
		"BASALT_WORKDIR=/go",
		"BASALT_PRIVILEGED=1",
	} {
		if !slices.Contains(full.Env, want) {
			t.Errorf("missing %s in %v", want, full.Env)
		}
	}
	if full.Stdout != &outBuf || full.Stderr != &errBuf {
		t.Errorf("custom writers mismatch")
	}
	full.Stdout = &logFile
	if full.Stdout != &logFile {
		t.Errorf("detach override did not win")
	}
}

func TestInitArgsAndSync(t *testing.T) {
	got, err := parseInitArgs([]string{"/proc/self/exe", "__init", "/bin/echo", "hello"})
	must(t, err)
	if !reflect.DeepEqual(got, []string{"/bin/echo", "hello"}) {
		t.Errorf("got %v", got)
	}
	if _, err := parseInitArgs([]string{"/proc/self/exe", "__init"}); err == nil {
		t.Error("expected error when no command is given")
	}
	if !IsInitProcess([]string{"/proc/self/exe", "__init", "/bin/sh"}) || IsInitProcess([]string{"basalt", "run", "alpine"}) || IsInitProcess([]string{"basalt"}) {
		t.Error("IsInitProcess mismatch")
	}
	for _, input := range [][]byte{nil, {0}, {syncReady}} {
		err := waitForParent(bytes.NewReader(input))
		if (err == nil) != (len(input) == 1 && input[0] == syncReady) {
			t.Errorf("waitForParent(%v) = %v", input, err)
		}
	}
}

func TestDNSAndHosts(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "resolv.conf")
	must(t, os.WriteFile(p, []byte("# comment\nnameserver 10.0.0.1\nsearch example.com\nnameserver 10.0.0.2\n"), 0644))
	if ns := parseNameservers(p); !reflect.DeepEqual(ns, []string{"10.0.0.1", "10.0.0.2"}) {
		t.Errorf("parseNameservers = %v", ns)
	}
	if got := parseNameservers(filepath.Join(dir, "nope")); got != nil {
		t.Errorf("missing file = %v", got)
	}
	if !allLoopback([]string{"127.0.0.53", "127.0.0.1"}) || allLoopback([]string{"127.0.0.1", "10.0.0.1"}) || allLoopback(nil) {
		t.Error("allLoopback mismatch")
	}
	merged := t.TempDir()
	must(t, writeHosts(merged, "172.18.0.2", "myhost"))
	data, err := os.ReadFile(filepath.Join(merged, "etc", "hosts"))
	must(t, err)
	if s := string(data); !strings.Contains(s, "127.0.0.1") || !strings.Contains(s, "172.18.0.2\tmyhost") {
		t.Errorf("hosts content:\n%s", s)
	}
}

func TestMergeEnv(t *testing.T) {
	got := mergeEnv(
		[]string{"PATH=/usr/bin", "HOME=/root", "HTTPS_PROXY=http://p:1", "BASALT_ROOTFS=/x", "BASALT_IMAGE_ENV=[]"},
		[]string{"PATH=/usr/local/go/bin:/usr/bin", "GOLANG=1.22"},
		[]string{"GOLANG=override", "EXTRA=1"},
	)
	for _, kv := range got {
		if strings.HasPrefix(kv, "BASALT_") {
			t.Errorf("BASALT_ var leaked: %q", kv)
		}
	}
	for _, want := range []string{"PATH=/usr/local/go/bin:/usr/bin", "GOLANG=override", "HTTPS_PROXY=http://p:1", "HOME=/root", "EXTRA=1"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %q in %v", want, got)
		}
	}
}

func TestLogsAndIDs(t *testing.T) {
	if got := logPath("/var/lib/basalt", "abc"); got != "/var/lib/basalt/containers/abc/output.log" {
		t.Errorf("logPath = %q", got)
	}
	root := t.TempDir()
	if data, err := ReadLogs(root, "abc"); err != nil || len(data) != 0 {
		t.Fatalf("missing log: %q %v", data, err)
	}
	dir := filepath.Join(root, "containers", "abc")
	must(t, os.MkdirAll(dir, 0755))
	must(t, os.WriteFile(filepath.Join(dir, "output.log"), []byte("hello\nworld\n"), 0644))
	if data, err := ReadLogs(root, "abc"); err != nil || string(data) != "hello\nworld\n" {
		t.Fatalf("ReadLogs: %q %v", data, err)
	}
	id1, err := newContainerID()
	must(t, err)
	id2, err := newContainerID()
	must(t, err)
	if !id.Valid(id1) || id1 == id2 {
		t.Errorf("invalid or colliding IDs: %q %q", id1, id2)
	}
}

func TestRootfsInitHelpers(t *testing.T) {
	if !cgroup2Mounted("proc /proc proc rw 0 0\ncgroup2 /sys/fs/cgroup cgroup2 rw,nosuid 0 0\n") ||
		cgroup2Mounted("proc /proc proc rw 0 0\nsysfs /sys sysfs rw 0 0\n") ||
		cgroup2Mounted("tmpfs /sys/fs/cgroup tmpfs rw 0 0\n") {
		t.Error("cgroup2Mounted mismatch")
	}
	want := map[string][2]uint32{
		"/dev/null": {1, 3}, "/dev/zero": {1, 5}, "/dev/full": {1, 7},
		"/dev/random": {1, 8}, "/dev/urandom": {1, 9}, "/dev/tty": {5, 0},
	}
	if len(standardDevNodes) != len(want) {
		t.Fatalf("got %d nodes, want %d", len(standardDevNodes), len(want))
	}
	for _, d := range standardDevNodes {
		if w, ok := want[d.Path]; !ok || w[0] != d.Major || w[1] != d.Minor {
			t.Errorf("node %s = (%d,%d) unexpected", d.Path, d.Major, d.Minor)
		}
	}
	for _, k := range []string{"/dev/fd", "/dev/stdin", "/dev/stdout", "/dev/stderr"} {
		if _, ok := devSymlinks[k]; !ok {
			t.Errorf("missing symlink %s", k)
		}
	}
}
