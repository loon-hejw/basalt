package runtime

import (
	"testing"

	"github.com/hejw/basalt/internal/core/id"
)

func TestNewContainerID(t *testing.T) {
	id1, err := newContainerID()
	if err != nil {
		t.Fatalf("newContainerID error: %v", err)
	}
	if !id.Valid(id1) {
		t.Errorf("expected a 24-character hex instance ID, got %q", id1)
	}

	id2, err := newContainerID()
	if err != nil {
		t.Fatal(err)
	}
	if id1 == id2 {
		t.Error("two generated IDs collided")
	}
}
