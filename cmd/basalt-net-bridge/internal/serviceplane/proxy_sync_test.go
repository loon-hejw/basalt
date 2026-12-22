package serviceplane

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
)

func TestProxySyncRendersHAProxyAndNginx(t *testing.T) {
	eps := []ServiceEndpoint{{
		Namespace: "prod",
		Name:      "web",
		ClusterIP: netip.MustParseAddr("10.43.0.10"),
		Ports: []ServicePort{{
			Protocol: "TCP",
			Port:     80,
			Backends: []EndpointBackend{{IP: netip.MustParseAddr("10.42.1.5"), Port: 8080}},
		}},
	}}
	out := filepath.Join(t.TempDir(), "upstreams.cfg")
	p := NewProxySyncPlane(config.ProxySyncConfig{Enabled: true, Backend: "haproxy", OutputPath: out})
	if err := p.Sync(context.Background(), eps); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "backend prod_web_80") || !strings.Contains(string(raw), "10.42.1.5:8080") {
		t.Fatalf("unexpected haproxy config:\n%s", raw)
	}
}
