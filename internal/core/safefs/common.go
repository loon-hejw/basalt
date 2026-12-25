package safefs

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

const MaxFile = 8 << 20

type DevNode struct {
	Path         string
	Major, Minor uint32
}

var StandardDevNodes = []DevNode{
	{"/dev/null", 1, 3},
	{"/dev/zero", 1, 5},
	{"/dev/full", 1, 7},
	{"/dev/random", 1, 8},
	{"/dev/urandom", 1, 9},
	{"/dev/tty", 5, 0},
}

var DevSymlinks = map[string]string{
	"/dev/fd":     "/proc/self/fd",
	"/dev/stdin":  "/proc/self/fd/0",
	"/dev/stdout": "/proc/self/fd/1",
	"/dev/stderr": "/proc/self/fd/2",
}

func ReadLimited(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if int64(len(b)) > max {
		return nil, fmt.Errorf("data exceeds %d bytes", max)
	}
	return b, err
}

// WorkspaceTarget checks a mount alias, not the current directory of a process.
func WorkspaceTarget(target string) error {
	if target == "" || target == "/workspace" {
		return nil
	}
	top, _, _ := strings.Cut(strings.TrimPrefix(target, "/"), "/")
	switch top {
	case "proc", "dev", "sys", "run", "cache", "tmp", "home", "workspace":
		return fmt.Errorf("workspace cannot be mounted under /%s", top)
	}
	if target == "/" || !path.IsAbs(target) || path.Clean(target) != target || strings.ContainsRune(target, 0) || target != "/"+top {
		return fmt.Errorf("workspace mount %q must be /workspace or an independent top-level directory", target)
	}
	return nil
}

var mountInfoUnescaper = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// UnescapeMountInfo decodes octal escape sequences used in /proc/*/mountinfo.
func UnescapeMountInfo(s string) string { return mountInfoUnescaper.Replace(s) }

// ScanMountInfo parses lines of a /proc/*/mountinfo file and calls fn with split fields.
func ScanMountInfo(mountInfoPath string, fn func(fields []string) error) error {
	f, err := os.Open(mountInfoPath)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 5 {
			continue
		}
		if err := fn(fields); err != nil {
			return err
		}
	}
	return sc.Err()
}
