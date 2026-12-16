package runtime

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/storage"
)

// logPath returns the combined stdout/stderr log file path for a container.
func logPath(root, id string) string {
	return filepath.Join(storage.ContainerDir(root, id), "output.log")
}

// openLogFile creates/truncates and opens a container's log file for writing.
func openLogFile(root, id string) (*os.File, error) {
	p := logPath(root, id)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	return f, nil
}

// ReadLogs returns a container's logged output. A missing log file yields empty
// output and no error (the container may not have written anything yet).
func ReadLogs(root, id string) ([]byte, error) {
	data, err := os.ReadFile(logPath(root, id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read logs for %q: %w", id, err)
	}
	return data, nil
}
