package console

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestConsoleRegisterAndServe(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux, Meta{Mode: "local", Version: "0.2.0", Driver: "native", AuthRequired: false}, true)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/console/" {
		t.Fatalf("expected root redirect to /console/, got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/console/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Basalt Sandbox Console") {
		t.Fatalf("expected index.html, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/console/app.js", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/v1/meta") {
		t.Fatalf("expected app.js, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/meta", nil))
	var got Meta
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Mode != "local" || got.AuthRequired {
		t.Fatalf("unexpected /v1/meta: %d %+v", rec.Code, got)
	}
}
