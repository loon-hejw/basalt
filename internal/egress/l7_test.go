package egress

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hejw/basalt/internal/policy"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestL7CheckAndAudit(t *testing.T) {
	var events []AuditEvent
	spec := &policy.Policy{
		Version:      1,
		Network:      "egress",
		AllowDomains: []string{"api.example.com"},
		HTTPRules: []policy.HTTPRule{
			{
				Host:          "api.example.com",
				Methods:       []string{"GET", "POST"},
				PathPrefixes:  []string{"/v1/models"},
				RedactHeaders: []string{"X-Internal-Token"},
			},
		},
	}
	if err := spec.Normalize(); err != nil {
		t.Fatal(err)
	}
	p := &Policy{Audit: func(e AuditEvent) { events = append(events, e) }}
	ca, err := p.Configure(spec, "acme", "alice")
	if err != nil || len(ca) == 0 {
		t.Fatalf("Configure with HTTPRules: ca=%d err=%v", len(ca), err)
	}

	reqOK := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/models/gpt", nil)
	redact, err := p.CheckL7("api.example.com", reqOK)
	if err != nil || len(redact) != 1 || redact[0] != "X-Internal-Token" {
		t.Fatalf("expected allow, got redact=%v err=%v", redact, err)
	}

	reqDenyMethod := httptest.NewRequest(http.MethodDelete, "https://api.example.com/v1/models/gpt", nil)
	if _, err := p.CheckL7("api.example.com", reqDenyMethod); err == nil {
		t.Fatal("expected DELETE to be denied")
	}

	reqDenyPath := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/admin", nil)
	if _, err := p.CheckL7("api.example.com", reqDenyPath); err == nil {
		t.Fatal("expected /v1/admin to be denied")
	}

	reqTraversal := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/models/../admin", nil)
	if _, err := p.CheckL7("api.example.com", reqTraversal); err == nil {
		t.Fatal("expected path traversal to be denied")
	}

	if len(events) != 4 || events[0].Decision != "allow" || events[1].Decision != "deny" || events[2].Decision != "deny" || events[3].Decision != "deny" {
		t.Fatalf("unexpected audit events: %+v", events)
	}
}

func TestHTTPVaultProvider(t *testing.T) {
	spec := &policy.Policy{
		Version:      1,
		Network:      "egress",
		AllowDomains: []string{"api.example.com"},
		Secrets:      []string{"API_KEY"},
	}
	if err := spec.Normalize(); err != nil {
		t.Fatal(err)
	}
	vault := &HTTPVaultProvider{
		BaseURL: "https://vault.internal",
		Token:   "vault-root-token",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer vault-root-token" || r.URL.Path != "/v1/credentials/issue" {
					t.Errorf("unexpected vault request: %s %s", r.Method, r.URL)
				}
				payload := `[{"name":"API_KEY","host":"api.example.com","header":"Authorization","scheme":"bearer","value":"short-lived-secret"}]`
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(payload)),
				}, nil
			}),
		},
	}
	p := &Policy{Provider: vault}
	ca, err := p.Configure(spec, "acme", "alice")
	if err != nil || len(ca) == 0 {
		t.Fatalf("vault Configure failed: err=%v", err)
	}
	if len(p.broker.hosts["api.example.com"]) != 1 || p.broker.hosts["api.example.com"][0].value != "short-lived-secret" {
		t.Fatalf("unexpected broker bindings: %+v", p.broker.hosts)
	}
}
