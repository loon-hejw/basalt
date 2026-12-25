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
	req := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	if rec := req("/healthz"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 before ready, got %d", rec.Code)
	}
	s.SetTunnelReady(true)
	s.SetSynced(true)
	s.SetPeersCount(2)
	s.SetServicesCount(3)
	s.RecordReconcile(nil)
	if rec := req("/healthz"); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when ready, got %d", rec.Code)
	}
	if body := req("/metrics").Body.String(); !strings.Contains(body, "basalt_net_bridge_ready 1") || !strings.Contains(body, "basalt_net_bridge_peers 2") {
		t.Fatalf("unexpected metrics body: %s", body)
	}
	s.RecordReconcile(errors.New("apiserver disconnected"))
	if rec := req("/healthz"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 after reconcile error, got %d", rec.Code)
	}
}
