package microvm

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/preview"
)

// PreviewTransport connects only to the host-facing agent endpoint in the given VM.
func (c Config) PreviewTransport(key string) http.RoundTripper {
	return preview.Transport(func(ctx context.Context) (net.Conn, error) {
		if !id.Valid(key) {
			return nil, os.ErrInvalid
		}
		m := newMachine(key, c.VM)
		return guestDial(filepath.Join(m.jail, "v.sock"))(ctx)
	})
}
