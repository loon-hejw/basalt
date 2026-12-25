package serviceplane

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
)

type ProxySyncPlane struct {
	cfg         config.ProxySyncConfig
	reloadFn    func(string) error
	mu          sync.Mutex
	lastContent string
}

func NewProxySyncPlane(cfg config.ProxySyncConfig) *ProxySyncPlane {
	return &ProxySyncPlane{
		cfg:      cfg,
		reloadFn: func(cmdline string) error { return config.ExecReload("proxy", cmdline) },
	}
}

func (p *ProxySyncPlane) Render(endpoints []ServiceEndpoint) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Managed by basalt-net-bridge (%s)\n", p.cfg.Backend)
	repl := strings.NewReplacer("/", "_", "-", "_")
	for _, ep := range endpoints {
		for _, sp := range ep.Ports {
			name := repl.Replace(fmt.Sprintf("%s_%s_%d", ep.Namespace, ep.Name, sp.Port))
			if p.cfg.Backend == "nginx" {
				fmt.Fprintf(&b, "upstream %s {\n", name)
				for _, bk := range sp.Backends {
					fmt.Fprintf(&b, "    server %s:%d;\n", bk.IP, bk.Port)
				}
				b.WriteString("}\n")
			} else {
				fmt.Fprintf(&b, "backend %s\n    balance roundrobin\n", name)
				for i, bk := range sp.Backends {
					fmt.Fprintf(&b, "    server pod%d %s:%d check\n", i, bk.IP, bk.Port)
				}
			}
		}
	}
	return b.String()
}

func (p *ProxySyncPlane) Sync(_ context.Context, endpoints []ServiceEndpoint) error {
	if !p.cfg.Enabled {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return config.WriteAndReload(p.cfg.OutputPath, p.Render(endpoints), p.cfg.ReloadCmd, &p.lastContent, p.reloadFn)
}
