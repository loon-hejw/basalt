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

type Credentials struct{ Username, Password string }

func (c Credentials) IsEmpty() bool { return c.Username == "" && c.Password == "" }

type authEntry struct {
	Auth string `json:"auth"`
}
type configFile struct {
	Auths map[string]authEntry `json:"auths"`
}

func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/root"
	}
	return filepath.Join(home, ".basalt", "config.json")
}

func load(path string) (configFile, error) {
	cf := configFile{Auths: map[string]authEntry{}}
	if err := storage.ReadJSON(path, &cf); err != nil && !os.IsNotExist(err) {
		return cf, fmt.Errorf("read credentials %s: %w", path, err)
	}
	if cf.Auths == nil {
		cf.Auths = map[string]authEntry{}
	}
	return cf, nil
}

func updateConfig(path string, fn func(*configFile)) error {
	lock, err := storage.Lock(path+".lock", false, 0700)
	if err != nil {
		return err
	}
	defer lock.Close()
	cf, err := load(path)
	if err != nil {
		return err
	}
	fn(&cf)
	return storage.WriteJSON(path, cf, 0700, 0600)
}

func Save(path, registry string, creds Credentials) error {
	return updateConfig(path, func(cf *configFile) {
		cf.Auths[registry] = authEntry{Auth: base64.StdEncoding.EncodeToString([]byte(creds.Username + ":" + creds.Password))}
	})
}

func Remove(path, registry string) error {
	return updateConfig(path, func(cf *configFile) { delete(cf.Auths, registry) })
}

func Resolve(path, registry string, override Credentials, env map[string]string) Credentials {
	if !override.IsEmpty() {
		return override
	}
	get := os.Getenv
	if env != nil {
		get = func(k string) string { return env[k] }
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
			if user, pass, ok := strings.Cut(string(dec), ":"); ok {
				return Credentials{Username: user, Password: pass}
			}
		}
	}
	return Credentials{}
}
