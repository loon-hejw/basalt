package main

import (
	"strings"
	"testing"
)

func TestGreeting(t *testing.T) {
	got := greeting()
	if !strings.HasPrefix(got, "hello from basalt CI") {
		t.Fatalf("unexpected greeting: %q", got)
	}
	if !strings.Contains(got, version) {
		t.Errorf("greeting %q should contain version %q", got, version)
	}
}
