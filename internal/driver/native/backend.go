package native

import (
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/sandbox/session"
)

func New(m *session.Manager) *session.Backend {
	return &session.Backend{Kind: driver.Native, Manager: m, Caps: driver.Capabilities{Modes: []driver.Mode{driver.ModeSession, driver.ModeJob}, Networks: []driver.NetworkPolicy{driver.NetNone, driver.NetEgress}, SupportsRootless: true, SupportsColdMigrate: true}}
}
