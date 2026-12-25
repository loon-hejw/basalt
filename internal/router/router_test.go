package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type mockRT func(*http.Request) (*http.Response, error)

func (f mockRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFleetRouterFanoutAndPrefixProxy(t *testing.T) {
	transport := mockRT(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/clone") {
			var body struct{ Count int `json:"count"` }
			_ = json.NewDecoder(req.Body).Decode(&body)
			cell, _, _ := strings.Cut(req.URL.Host, ".")
			children := make([]string, body.Count)
			for i := range body.Count {
				children[i] = fmt.Sprintf("%s-sb%d", cell, i)
			}
			raw, _ := json.Marshal(map[string]any{"id": "batch-" + cell, "children": children})
			return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Cell-Host": {req.URL.Host}}, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
	})
	router, err := NewFleetRouter([]CellConfig{
		{ID: "cell1", Endpoint: "https://cell1.internal", MaxSandboxes: 5000},
		{ID: "cell2", Endpoint: "https://cell2.internal", MaxSandboxes: 5000},
		{ID: "cell3", Endpoint: "https://cell3.internal", MaxSandboxes: 5000},
	}, transport)
	if err != nil {
		t.Fatal(err)
	}
	router.SetCellHealth("cell1", true, 5000, []string{"cp-warm"})
	router.SetCellHealth("cell2", true, 5000, nil)
	router.SetCellHealth("cell3", false, 5000, nil)

	plan, err := router.PlanFanout("cp-warm", 8000)
	if err != nil || plan["cell1"] != 5000 || plan["cell2"] != 3000 || plan["cell3"] != 0 {
		t.Fatalf("unexpected fanout plan: %+v err=%v", plan, err)
	}
	h := router.Handler()
	req := httptest.NewRequest(http.MethodPost, "/v1/checkpoints/cp-warm/clone", strings.NewReader(`{"count":10,"ttl_seconds":60}`))
	req.Header.Set("Idempotency-Key", "idem-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out struct{ Children []string `json:"children"` }
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &out) != nil || len(out.Children) != 10 {
		t.Fatalf("clone status=%d body=%s", rec.Code, rec.Body.String())
	}
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/v1/sandboxes/cell2-sb0", nil))
	if getRec.Code != http.StatusOK || getRec.Header().Get("X-Cell-Host") != "cell2.internal" {
		t.Fatalf("expected O(1) route to cell2.internal, got status=%d host=%q", getRec.Code, getRec.Header().Get("X-Cell-Host"))
	}
	mRec := httptest.NewRecorder()
	h.ServeHTTP(mRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(mRec.Body.String(), "basalt_fleet_cells_healthy 2") {
		t.Fatalf("unexpected metrics: %s", mRec.Body.String())
	}
}
