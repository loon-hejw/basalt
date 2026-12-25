package slb

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/config"
	"github.com/hejw/basalt/cmd/basalt-net-bridge/internal/health"
)

func TestGenerateBundleValidConfigAndDoctor(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "slb")
	written, err := GenerateBundle(InitOptions{
		VIP:       "10.216.8.99",
		Interface: "eth0",
		VNodeName: "slb-edge-1",
		OutDir:    dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 6 {
		t.Fatalf("expected 6 files, got %d", len(written))
	}
	cfgPath := filepath.Join(dir, "slb.yaml")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("generated slb.yaml failed config.Load: %v", err)
	}
	if cfg.VirtualNode.Name != "slb-edge-1" || cfg.Scope.RouteProtocol != 188 {
		t.Fatalf("unexpected loaded config: %+v", cfg)
	}
	var out bytes.Buffer
	if err := RunDoctor(&out, cfgPath); err != nil {
		t.Fatalf("doctor failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "safety-guard") {
		t.Fatalf("unexpected doctor output: %s", out.String())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchAndWriteStatus(t *testing.T) {
	hs := health.NewState("bgp-bird")
	hs.SetTunnelReady(true)
	hs.SetSynced(true)
	hs.SetPeersCount(4)
	hs.SetServicesCount(12)
	hs.RecordReconcile(nil)

	handler := hs.Handler()
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Result(), nil
	})}

	st, err := FetchStatus(context.Background(), "http://slb.local:19090", client)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Ready || st.Driver != "bgp-bird" || st.Peers != 4 || st.Services != 12 {
		t.Fatalf("unexpected status: %+v", st)
	}
	var buf bytes.Buffer
	if err := WriteStatus(&buf, st, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "READY") || !strings.Contains(buf.String(), "bgp-bird") {
		t.Fatalf("unexpected rendered status: %s", buf.String())
	}
}
