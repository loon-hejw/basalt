// Package volume manages named data volumes and resolves -v mount specs.
package volume

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/hejw/basalt/internal/core/storage"
)

const DefaultRoot = storage.DefaultRoot

type Store struct{ Root string }

func NewStore(root string) *Store   { return &Store{Root: root} }
func DefaultStore() *Store          { return NewStore(DefaultRoot) }
func (s *Store) volumesDir() string { return filepath.Join(s.Root, "volumes") }

// Path is a stable volume identifier. Only its data subdirectory is mounted.
func (s *Store) Path(name string) string   { return filepath.Join(s.volumesDir(), ".v2", name) }
func (s *Store) legacy(name string) string { return filepath.Join(s.volumesDir(), name) }

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func (s *Store) Lock() (*os.File, error) {
	if err := storage.PrivateStateRoot(s.Root); err != nil {
		return nil, err
	}
	for _, dir := range []string{s.volumesDir(), filepath.Join(s.volumesDir(), ".v2")} {
		if err := storage.PrivateDirectory(dir); err != nil {
			return nil, err
		}
	}
	return storage.Lock(filepath.Join(s.volumesDir(), ".lock"), false, 0700)
}

func directory(path string) (bool, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !st.IsDir() {
		return false, fmt.Errorf("expected a physical directory: %s", path)
	}
	return true, nil
}

func (s *Store) Create(name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("invalid volume name %q", name)
	}
	lock, err := s.Lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	return s.create(name)
}

func (s *Store) create(name string) error {
	old, err := directory(s.legacy(name))
	if err != nil {
		return err
	}
	if old {
		return fmt.Errorf("legacy volume %q requires offline volume migrate", name)
	}
	exists, err := directory(s.Path(name))
	if err != nil {
		return err
	}
	if exists {
		return storage.PrivateDirectory(s.Path(name))
	}
	return os.Mkdir(s.Path(name), 0700)
}

type ownership struct {
	Class    string
	UID, GID int
}

func ValidName(name string) bool { return validName.MatchString(name) }

func (s *Store) IsLegacySource(source string) bool {
	name := filepath.Base(source)
	return ValidName(name) && source == s.legacy(name)
}

// Attach resolves current and historical named-volume identifiers under the store lock.
func (s *Store) Attach(source string, restricted bool, uid, gid int, rootless ...bool) (string, error) {
	name := filepath.Base(source)
	if !ValidName(name) || (source != s.Path(name) && source != s.legacy(name)) {
		return "", fmt.Errorf("invalid named volume source %q", source)
	}
	if err := s.create(name); err != nil {
		return "", err
	}
	want := ownership{Class: "privileged"}
	if restricted {
		if len(rootless) > 0 && rootless[0] {
			want = ownership{"rootless", uid, gid}
		} else if uid < 65536 || gid < 65536 {
			return "", errors.New("restricted volume requires subordinate owners")
		} else {
			want = ownership{"restricted", uid, gid}
		}
	}
	path := s.Path(name)
	meta := filepath.Join(path, "owners.json")
	data := filepath.Join(path, "data")
	var found ownership
	err := storage.ReadJSON(meta, &found)
	if errors.Is(err, os.ErrNotExist) {
		// No payload can access data until the ownership record is durable.
		if err = os.Mkdir(data, 0755); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		if _, err = directory(data); err != nil {
			return "", err
		}
		if err = os.Chown(data, want.UID, want.GID); err != nil {
			return "", err
		}
		err = storage.WriteJSON(meta, want, 0700, 0600)
	} else if err == nil && found != want {
		return "", fmt.Errorf("volume %q has incompatible ownership or privilege class", name)
	}
	if err != nil {
		return "", err
	}
	if ok, err := directory(data); !ok || err != nil {
		return "", fmt.Errorf("volume %q has no physical data directory", name)
	}
	return data, nil
}

func (s *Store) List() ([]string, error) {
	if _, err := os.Stat(s.volumesDir()); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	lock, err := s.Lock()
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	var names []string
	for _, dir := range []string{s.volumesDir(), filepath.Dir(s.Path("volume"))} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() && validName.MatchString(e.Name()) {
				names = append(names, e.Name())
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func (s *Store) Remove(name string, checkUnused func() error) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("invalid volume name %q", name)
	}
	lock, err := s.Lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	if old, err := directory(s.legacy(name)); err != nil {
		return err
	} else if old {
		return fmt.Errorf("legacy volume %q requires offline migration", name)
	}
	if _, err = directory(s.Path(name)); err != nil {
		return err
	}
	if err := checkUnused(); err != nil {
		return err
	}
	return os.RemoveAll(s.Path(name))
}
