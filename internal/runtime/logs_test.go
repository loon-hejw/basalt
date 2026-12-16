package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLogPath(t *testing.T) {
	got := logPath("/var/lib/basalt", "abc")
	want := "/var/lib/basalt/containers/abc/output.log"
	if got != want {
		t.Errorf("logPath = %q, want %q", got, want)
	}
}

func TestReadLogs(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "containers", "abc")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "output.log"), []byte("hello\nworld\n"), 0644); err != nil {
		t.Fatal(err)
	}
	data, err := ReadLogs(root, "abc")
	if err != nil {
		t.Fatalf("ReadLogs: %v", err)
	}
	if string(data) != "hello\nworld\n" {
		t.Errorf("logs = %q", data)
	}
}

func TestReadLogsMissing(t *testing.T) {
	// No log file yet → return empty, no error (container may not have logged).
	data, err := ReadLogs(t.TempDir(), "abc")
	if err != nil {
		t.Fatalf("expected no error for missing log, got %v", err)
	}
	if len(data) != 0 {
		t.Errorf("expected empty, got %q", data)
	}
}
