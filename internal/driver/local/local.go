// Package local selects a backend supported by this host.
package local

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/sandbox/session"
)

type Options struct{ StateRoot, Bundle, VMConfig, Executable, SessionDir string }

func (o Options) Root() (string, error) {
	if p := cmp.Or(o.StateRoot, os.Getenv("BASALT_ROOT")); p != "" {
		if !filepath.IsAbs(p) {
			return "", errors.New("state root must be absolute")
		}
		return p, nil
	}
	if useSystemStore() {
		return storage.DefaultRoot, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		if bundle, e := o.bundlePath(); e == nil && bundle != "" {
			return filepath.Join(bundle, "data"), nil
		}
		return "", err
	}
	return userDataRoot(base)
}

func (o Options) bundlePath() (string, error) {
	if bundle := cmp.Or(o.Bundle, os.Getenv("BASALT_BUNDLE")); bundle != "" {
		return bundle, nil
	}
	exe := o.Executable
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return "", err
		}
	}
	exe, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	bundle := filepath.Dir(exe)
	if _, err = os.Stat(filepath.Join(bundle, "runtime", "sources.lock")); err == nil {
		return bundle, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return "", nil
}

func (o Options) Sessions(root string) (*session.Manager, error) {
	bundle, err := o.bundlePath()
	if err != nil {
		return nil, err
	}
	if o.SessionDir != "" {
		return session.OpenAt(bundle, o.SessionDir)
	}
	if bundle != "" && o.StateRoot == "" {
		return session.Open(bundle)
	}
	return session.OpenAt(bundle, filepath.Join(cmp.Or(o.StateRoot, root), "sessions"))
}

func Open(name string, o Options) (driver.Backend, error) {
	root, err := o.Root()
	if err != nil {
		return nil, err
	}
	return open(name, o, root)
}
