package policyfile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/policy"
)

func TestPolicyFormatsAndCeiling(t *testing.T) {
	dir := t.TempDir()
	load := func(name, body string) (*policy.Policy, error) {
		t.Helper()
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return Load(f)
	}
	a, err := load("a.json", `{"version":1,"allow_domains":["GIT.Example.com."],"deny_read":["/workspace/private"],"timeout_seconds":10}`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := load("b.yaml", "version: 1\nallow_domains: [git.example.com]\ndeny_read: [/workspace/private]\ntimeout_seconds: 10\n")
	if err != nil || a.Digest() != b.Digest() {
		t.Fatal(err, "different policy digests")
	}
	if a.PermitsRead("/workspace/private/a") || !a.PermitsRead("/workspace/private-copy") {
		t.Fatal("directory boundary")
	}
	for _, bad := range []string{"version: 1\nunknown_key: 2", "version: 1\nallow_domains: ['*.example.com']", "version: 1\n---\nversion: 1"} {
		if _, err := load("bad.yaml", bad); err == nil {
			t.Fatal(bad)
		}
	}
	p, err := policy.Restrict(&policy.Policy{Version: 1, TimeoutSeconds: 100, AllowDomains: []string{"other.example.com"}}, a)
	if err != nil || p.TimeoutSeconds != 10 || p.AllowDomains == nil || len(p.AllowDomains) != 0 || p.PermitsRead("/workspace/private") {
		t.Fatal(p, err)
	}
}
