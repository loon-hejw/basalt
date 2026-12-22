package serviceplane

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
		cfg: cfg,
		reloadFn: func(cmdline string) error {
			fields := strings.Fields(cmdline)
			if len(fields) == 0 {
				return nil
			}
			out, err := exec.Command(fields[0], fields[1:]...).CombinedOutput()
			if err != nil {
				return fmt.Errorf("reload proxy (%s): %w: %s", cmdline, err, strings.TrimSpace(string(out)))
			}
			return nil
		},
	}
}

func (p *ProxySyncPlane) Render(endpoints []ServiceEndpoint) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Managed by basalt-net-bridge (%s)\n", p.cfg.Backend)
	for _, ep := range endpoints {
		for _, sp := range ep.Ports {
			name := strings.NewReplacer("/", "_", "-", "_").Replace(fmt.Sprintf("%s_%s_%d", ep.Namespace, ep.Name, sp.Port))
			if p.cfg.Backend == "nginx" {
				fmt.Fprintf(&b, "upstream %s {\n", name)
				for _, bk := range sp.Backends {
					fmt.Fprintf(&b, "    server %s:%d;\n", bk.IP, bk.Port)
				}
				fmt.Fprintf(&b, "}\n")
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
	content := p.Render(endpoints)
	if content == p.lastContent {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p.cfg.OutputPath), 0755); err != nil {
		return err
	}
	tmp := p.cfg.OutputPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0644); err != nil {
		return err
	}
	if err := os.Rename(tmp, p.cfg.OutputPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	p.lastContent = content
	if p.cfg.ReloadCmd != "" && p.reloadFn != nil {
		return p.reloadFn(p.cfg.ReloadCmd)
	}
	return nil
}

func (p *ProxySyncPlane) Cleanup() error { return nil }
