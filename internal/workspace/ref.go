// Package workspace publishes file-level changes from isolated sandbox sessions.
package workspace

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"
)

type Ref struct {
	Tenant string `json:"tenant"`
	Owner  string `json:"owner"`
	Name   string `json:"workspace_id"`
}

func identifier(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func (r Ref) Bind(uid int) (*Ref, error) {
	if r.Name == "" {
		if r.Tenant != "" || r.Owner != "" {
			return nil, errors.New("--tenant and --owner require --workspace")
		}
		return nil, nil
	}
	r.Tenant = cmp.Or(r.Tenant, "local")
	r.Owner = cmp.Or(r.Owner, "uid-"+strconv.Itoa(uid))
	if !identifier(r.Name) || !identifier(r.Tenant) || !identifier(r.Owner) {
		return nil, errors.New("workspace, tenant and owner must be nonempty UTF-8 identifiers without NUL")
	}
	return &r, nil
}

func (r Ref) Key() string {
	sum := sha256.Sum256([]byte(r.Tenant + "\x00" + r.Owner + "\x00" + r.Name))
	return hex.EncodeToString(sum[:])
}

func (r Ref) Namespace() (string, error) {
	if !identifier(r.Name) || !identifier(r.Tenant) || !identifier(r.Owner) {
		return "", fmt.Errorf("invalid workspace binding")
	}
	return path.Join("projects-v1", r.Key()), nil
}

type Head struct{ Revision, ETag string }

type Revisions interface {
	Head(context.Context) (Head, error)
	Advance(context.Context, Head, string) (bool, error)
	Upload(context.Context, string, *os.File) error
	Download(context.Context, string) (io.ReadCloser, error)
	DiscardRevision(context.Context, string) error
}

type Change struct {
	Save     bool
	Revision string
	Resolve  []string
}

type Report struct {
	Status    string   `json:"status"`
	Base      string   `json:"base_revision"`
	Revision  string   `json:"revision"`
	Conflicts []string `json:"conflicts,omitempty"`
}

func (r *Report) Rejected() bool { return r.Status == "conflict" || r.Status == "stale_revision" }
