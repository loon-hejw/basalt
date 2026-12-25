package tracecontext

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

type stubRT struct {
	gotHeader string
	closed    bool
}

func (s *stubRT) RoundTrip(r *http.Request) (*http.Response, error) {
	s.gotHeader = r.Header.Get("traceparent")
	return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
}
func (s *stubRT) CloseIdleConnections() { s.closed = true }

func TestTraceContextValidationAndPropagation(t *testing.T) {
	const validTP = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	if Value(With(context.Background(), validTP)) != validTP {
		t.Fatal("valid traceparent rejected")
	}
	for _, bad := range []string{
		"",
		"ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01",
		"not-a-traceparent",
	} {
		if Value(With(context.Background(), bad)) != "" {
			t.Fatalf("invalid traceparent accepted: %q", bad)
		}
	}
	stub := &stubRT{}
	tr := Transport{Base: stub, Name: "test.client"}
	req, _ := http.NewRequestWithContext(With(context.Background(), validTP), http.MethodGet, "http://example.invalid/", nil)
	if _, err := tr.RoundTrip(req); err != nil || stub.gotHeader != validTP {
		t.Fatalf("RoundTrip err=%v header=%q", err, stub.gotHeader)
	}
	tr.CloseIdleConnections()
	if !stub.closed {
		t.Fatal("CloseIdleConnections did not delegate")
	}
	var seen string
	in := httptest.NewRequest(http.MethodGet, "/", nil)
	in.Header.Set("traceparent", validTP)
	Handler("test.server", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = Value(r.Context())
		w.WriteHeader(204)
	})).ServeHTTP(httptest.NewRecorder(), in)
	if seen != validTP {
		t.Fatalf("handler saw %q, want %q", seen, validTP)
	}
}
