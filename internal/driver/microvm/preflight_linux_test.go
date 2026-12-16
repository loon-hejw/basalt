package microvm

import (
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/driver"
)

func TestCreateChecksKVMBeforeStorageAndImage(t *testing.T) {
	if KVM() == nil {
		t.Skip("host has usable KVM")
	}
	// No image store or mounted storage is needed to diagnose unavailable KVM.
	b := &Backend{}
	_, err := b.Create(t.Context(), driver.Spec{Mode: driver.ModeSession, Image: "alpine", Storage: "nfs"})
	if err == nil || !strings.Contains(err.Error(), "requires KVM") {
		t.Fatal(err)
	}
}
