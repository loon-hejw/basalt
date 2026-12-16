package native

import (
	"testing"

	"github.com/hejw/basalt/internal/driver"
)

func TestNativeAdmission(t *testing.T) {
	b := New(nil)
	s := driver.Spec{Mode: driver.ModeSession, Network: driver.NetEgress, WorkingDir: "/workspace/project"}
	if err := driver.Validate(b.Name(), b.Capabilities(), s); err != nil {
		t.Fatal(err)
	}
	s.Image = "alpine"
	if err := driver.Validate(b.Name(), b.Capabilities(), s); err == nil {
		t.Fatal("accepted an OCI image")
	}
}
