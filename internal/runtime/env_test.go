package runtime

import (
	"strings"
	"testing"
)

func envVal(env []string, key string) (string, bool) {
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			return kv[len(key)+1:], true
		}
	}
	return "", false
}

func TestMergeEnvPrecedence(t *testing.T) {
	host := []string{"PATH=/usr/bin", "HOME=/root", "HTTPS_PROXY=http://p:1"}
	image := []string{"PATH=/usr/local/go/bin:/usr/bin", "GOLANG=1.22"}
	explicit := []string{"GOLANG=override", "EXTRA=1"}

	got := mergeEnv(host, image, explicit)

	if v, _ := envVal(got, "PATH"); v != "/usr/local/go/bin:/usr/bin" {
		t.Errorf("PATH = %q, want image PATH to win", v)
	}
	if v, _ := envVal(got, "GOLANG"); v != "override" {
		t.Errorf("GOLANG = %q, want explicit to win", v)
	}
	if v, _ := envVal(got, "HTTPS_PROXY"); v != "http://p:1" {
		t.Errorf("HTTPS_PROXY = %q, want host value preserved", v)
	}
	if v, _ := envVal(got, "HOME"); v != "/root" {
		t.Errorf("HOME = %q", v)
	}
	if _, ok := envVal(got, "EXTRA"); !ok {
		t.Error("EXTRA missing")
	}
}

func TestMergeEnvStripsInternalVars(t *testing.T) {
	host := []string{"PATH=/usr/bin", "BASALT_ROOTFS=/x", "BASALT_IMAGE_ENV=[]", "FOO=bar"}
	got := mergeEnv(host)
	for _, kv := range got {
		if strings.HasPrefix(kv, "BASALT_") {
			t.Errorf("BASALT_ var leaked: %q", kv)
		}
	}
	if _, ok := envVal(got, "FOO"); !ok {
		t.Error("FOO should survive")
	}
}
