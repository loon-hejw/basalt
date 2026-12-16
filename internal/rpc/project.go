package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/hejw/basalt/internal/core/filetree"
	taskid "github.com/hejw/basalt/internal/core/id"
)

const BaseHeader = "X-Basalt-Base"

// Only the private host-to-guest vsock server exposes this streaming endpoint.
func (c *Client) projectFiles(ctx context.Context, method, rev string, data io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://sandbox"+WorkspaceFilesPath, data)
	if err != nil {
		return nil, err
	}
	req.Header.Set(BaseHeader, rev)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("guest workspace: %s: %s", resp.Status, b)
	}
	return resp, nil
}

func (c *Client) Export(ctx context.Context, f *os.File) (string, error) {
	resp, err := c.projectFiles(ctx, http.MethodGet, "", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	base := resp.Header.Get(BaseHeader)
	if base != "" && !taskid.Valid(base) {
		return "", errors.New("invalid guest workspace base")
	}
	err = filetree.CopyLimited(f, resp.Body, filetree.DefaultArchiveBytes)
	return base, err
}

func (c *Client) Install(ctx context.Context, f *os.File, rev string) error {
	// The caller owns f across uploads and retries.
	resp, err := c.projectFiles(ctx, http.MethodPut, rev, struct{ io.Reader }{f})
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// ForwardWorkspace is used on the supervisor's root-only control socket.
func (c *Client) ForwardWorkspace(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		http.Error(w, "expected GET or PUT", http.StatusMethodNotAllowed)
		return
	}
	resp, err := c.projectFiles(r.Context(), r.Method, r.Header.Get(BaseHeader), r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.Header().Set(BaseHeader, resp.Header.Get(BaseHeader))
	if _, err = io.Copy(w, resp.Body); err != nil {
		panic(http.ErrAbortHandler)
	}
}
