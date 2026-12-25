//go:build darwin || linux

package safefs

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func ReadFile(root *os.Root, path string) ([]byte, error) { return ReadFileChecked(root, path, nil) }

func ReadFileChecked(root *os.Root, path string, allowed func(string) bool) ([]byte, error) {
	f, err := OpenReadChecked(root, path, allowed)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ReadLimited(f, MaxFile)
}

func OpenReadChecked(root *os.Root, path string, allowed func(string) bool) (*os.File, error) {
	if allowed != nil && !allowed(filepath.Join("/workspace", path)) {
		return nil, os.ErrPermission
	}
	f, err := root.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			f.Close()
		}
	}()
	if st, err := f.Stat(); err != nil {
		return nil, err
	} else if !st.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	if allowed != nil {
		actual, err := descriptorPath(f)
		if err != nil {
			return nil, err
		}
		base, err := filepath.EvalSymlinks(root.Name())
		if err != nil {
			return nil, err
		}
		if base, err = filepath.Abs(base); err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(base, actual)
		if err != nil || !filepath.IsLocal(rel) || !allowed(filepath.Join("/workspace", rel)) {
			return nil, os.ErrPermission
		}
	}
	keep = true
	return f, nil
}

func WriteFile(root *os.Root, path string, data []byte) error {
	return write(root, path, data, 0644, true)
}

func WriteConfig(root *os.Root, path string, data []byte) error {
	return write(root, path, data, 0644, false)
}

func write(root *os.Root, path string, data []byte, mode os.FileMode, preserveMode bool) error {
	dir := filepath.Dir(path)
	if err := root.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if old, err := root.Lstat(path); err == nil {
		if !old.Mode().IsRegular() && (preserveMode || old.Mode()&os.ModeSymlink == 0) {
			return errors.New("expected a regular file")
		}
		if preserveMode {
			mode = old.Mode().Perm()
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp := filepath.Join(dir, ".write-"+rand.Text())
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	if err = f.Chmod(mode); err == nil {
		if _, err = f.Write(data); err == nil {
			err = f.Sync()
		}
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = root.Rename(tmp, path); err != nil {
		return err
	}
	parent, err := root.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func WriteJSON(dir, name string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return write(root, name, data, 0600, false)
}
