// Package auth manages registry credentials stored in ~/.basalt/config.json
// and resolves the effective credentials for a pull.
package auth

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hejw/basalt/internal/core/storage"
)

// Credentials is a username/password pair. Empty means anonymous.
type Credentials struct {
	Username string
	Password string
}

func (c Credentials) IsEmpty() bool { return c.Username == "" && c.Password == "" }

type authEntry struct {
	Auth string `json:"auth"` // base64(user:pass)
}

type configFile struct {
	Auths map[string]authEntry `json:"auths"`
}

// DefaultPath returns ~/.basalt/config.json.
func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/root"
	}
	return filepath.Join(home, ".basalt", "config.json")
}

func load(path string) (configFile, error) {
	cf := configFile{Auths: map[string]authEntry{}}
	if err := storage.ReadJSON(path, &cf); err != nil {
		if os.IsNotExist(err) {
			return cf, nil
		}
		return cf, fmt.Errorf("read credentials %s: %w", path, err)
	}
	if cf.Auths == nil {
		cf.Auths = map[string]authEntry{}
	}
	return cf, nil
}

// Save stores creds for registry into the config file (0600).
func Save(path, registry string, creds Credentials) error {
	lock, err := storage.Lock(path+".lock", false, 0700)
	if err != nil {
		return err
	}
	defer lock.Close()
	cf, err := load(path)
	if err != nil {
		return err
	}
	enc := base64.StdEncoding.EncodeToString([]byte(creds.Username + ":" + creds.Password))
	cf.Auths[registry] = authEntry{Auth: enc}
	return write(path, cf)
}

// Remove deletes stored creds for registry.
func Remove(path, registry string) error {
	lock, err := storage.Lock(path+".lock", false, 0700)
	if err != nil {
		return err
	}
	defer lock.Close()
	cf, err := load(path)
	if err != nil {
		return err
	}
	delete(cf.Auths, registry)
	return write(path, cf)
}

func write(path string, cf configFile) error {
	return storage.WriteJSON(path, cf, 0700, 0600)
}

// Resolve returns the effective credentials for registry. Precedence:
// non-empty flag override > env (BASALT_REGISTRY_USER/PASS) > config file >
// anonymous. env is injected for testability; pass nil to read os.Getenv.
func Resolve(path, registry string, override Credentials, env map[string]string) Credentials {
	if !override.IsEmpty() {
		return override
	}
	get := func(k string) string {
		if env != nil {
			return env[k]
		}
		return os.Getenv(k)
	}
	if u := get("BASALT_REGISTRY_USER"); u != "" {
		return Credentials{Username: u, Password: get("BASALT_REGISTRY_PASS")}
	}
	cf, err := load(path)
	if err != nil {
		return Credentials{}
	}
	if e, ok := cf.Auths[registry]; ok {
		if dec, err := base64.StdEncoding.DecodeString(e.Auth); err == nil {
			if i := strings.IndexByte(string(dec), ':'); i >= 0 {
				return Credentials{Username: string(dec[:i]), Password: string(dec[i+1:])}
			}
		}
	}
	return Credentials{}
}
