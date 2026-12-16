package state

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/storage"
)

// DefaultRoot is the default on-disk location, matching the image store root.
const DefaultRoot = storage.DefaultRoot

// Store reads and writes container metadata under <root>/containers/<id>/.
type Store struct {
	Root string
}

// NewStore returns a Store rooted at the given directory.
func NewStore(root string) *Store {
	return &Store{Root: root}
}

// DefaultStore returns a Store rooted at DefaultRoot.
func DefaultStore() *Store {
	return &Store{Root: DefaultRoot}
}

// containerDir returns <root>/containers/<id>.
func (s *Store) containerDir(id string) string {
	return storage.ContainerDir(s.Root, id)
}

// configPath returns the config.json path for a container.
func (s *Store) configPath(id string) string {
	return filepath.Join(s.containerDir(id), "config.json")
}

// Save writes the container's config.json, creating its directory if needed.
func (s *Store) Save(c *Container) error {
	if err := validID(c.ID); err != nil {
		return err
	}
	if err := storage.PrivateStateRoot(s.Root); err != nil {
		return err
	}
	if err := storage.PrivateDirectory(filepath.Join(s.Root, "containers")); err != nil {
		return err
	}
	return storage.WriteJSON(s.configPath(c.ID), c, 0700, 0600)
}

// Load reads a container's config.json by id.
func (s *Store) Load(id string) (*Container, error) {
	if err := validID(id); err != nil {
		return nil, err
	}
	if err := s.secureExisting(); err != nil {
		return nil, err
	}
	var c Container
	if err := storage.ReadJSON(s.configPath(id), &c); err != nil {
		return nil, fmt.Errorf("load container %q: %w", id, err)
	}
	if c.ID != id {
		return nil, fmt.Errorf("container identity mismatch for %q", id)
	}
	return &c, nil
}

// List returns all stored containers. A missing containers/ dir means none.
func (s *Store) List() ([]*Container, error) {
	if err := s.secureExisting(); err != nil {
		return nil, err
	}
	dir := filepath.Join(s.Root, "containers")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list containers: %w", err)
	}
	var out []*Container
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		c, err := s.Load(e.Name())
		if err != nil {
			// Skip dirs without a valid config (e.g. partially removed).
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

// Remove deletes a container's entire directory (config + upper/work/merged).
func (s *Store) Remove(id string) error {
	if err := validID(id); err != nil {
		return err
	}
	if err := os.RemoveAll(s.containerDir(id)); err != nil {
		return fmt.Errorf("remove container %q: %w", id, err)
	}
	return nil
}

// Container IDs are single path components. Older stores also contain human-readable IDs.
func validID(id string) error {
	if !filepath.IsLocal(id) || id == "." || filepath.Base(id) != id {
		return fmt.Errorf("invalid container ID %q", id)
	}
	return nil
}

func (s *Store) secureExisting() error {
	dir := filepath.Join(s.Root, "containers")
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if err := storage.PrivateStateRoot(s.Root); err != nil {
		return err
	}
	return storage.PrivateDirectory(dir)
}
