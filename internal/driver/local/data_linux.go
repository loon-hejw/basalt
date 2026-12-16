package local

import (
	"errors"
	"os"
	"path/filepath"
)

// Prefer the XDG data store, retaining an existing legacy image/session store
// when this user has not initialized a data store yet.
func userDataRoot(config string) (string, error) {
	base := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "share")
	}
	next := filepath.Join(base, "basalt")
	if _, err := os.Lstat(next); err == nil {
		return next, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	legacy := filepath.Join(config, "basalt")
	for _, name := range []string{"images", "layers", "containers", "sessions", "volumes", "pipelines"} {
		if info, err := os.Stat(filepath.Join(legacy, name)); err == nil && info.IsDir() {
			return legacy, nil
		}
	}
	return next, nil
}
