package health

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealthzAndMetricsTransitions(t *testing.T) {
	s := NewState("flannel-vxlan")
	h := s.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 before ready, got %d", rec.Code)
	}

	s.SetTunnelReady(true)
	s.SetSynced(true)
	s.SetPeersCount(2)
	s.SetServicesCount(3)
	s.RecordReconcile(nil)

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when ready, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(rec.Body.String(), "basalt_net_bridge_ready 1") || !strings.Contains(rec.Body.String(), "basalt_net_bridge_peers 2") {
		t.Fatalf("unexpected metrics body: %s", rec.Body.String())
	}

	s.RecordReconcile(errors.New("apiserver disconnected"))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 after reconcile error, got %d", rec.Code)
	}
}
