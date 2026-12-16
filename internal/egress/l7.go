package egress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/policy"
)

var errL7Denied = errors.New("request denied by L7 egress policy")

// AuditEvent captures an L7 egress decision without ever recording secret values or Authorization headers.
type AuditEvent struct {
	Timestamp time.Time `json:"timestamp"`
	Host      string    `json:"host"`
	Method    string    `json:"method"`
	Path      string    `json:"path"`
	Decision  string    `json:"decision"`
	Reason    string    `json:"reason,omitempty"`
}

// CredentialValue is a dynamically resolved short-lived secret returned by a CredentialProvider.
type CredentialValue struct {
	Name   string `json:"name"`
	Host   string `json:"host"`
	Header string `json:"header"`
	Scheme string `json:"scheme"`
	Value  string `json:"value"`
}

// CredentialProvider supplies short-lived host credentials (e.g., from Vault or STS)
// without ever placing plaintext secrets inside the sandbox.
type CredentialProvider interface {
	Resolve(ctx context.Context, spec *policy.Policy, tenant, owner string) ([]CredentialValue, error)
}

// HTTPVaultProvider fetches dynamic credentials from an external HTTPS Vault/STS endpoint.
type HTTPVaultProvider struct {
	BaseURL    string
	Token      string
	HTTPClient *http.Client
}

func (v *HTTPVaultProvider) Resolve(ctx context.Context, spec *policy.Policy, tenant, owner string) ([]CredentialValue, error) {
	if spec == nil || len(spec.Secrets) == 0 {
		return nil, nil
	}
	u, err := url.Parse(v.BaseURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("vault credential provider requires an HTTPS BaseURL")
	}
	body, err := json.Marshal(map[string]any{
		"tenant":  tenant,
		"owner":   owner,
		"secrets": spec.Secrets,
	})
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(v.BaseURL, "/") + "/v1/credentials/issue"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if v.Token != "" {
		req.Header.Set("Authorization", "Bearer "+v.Token)
	}
	hc := v.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("vault provider returned HTTP %d", resp.StatusCode)
	}
	var out []CredentialValue
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode vault credentials: %w", err)
	}
	return out, nil
}

// CheckL7 enforces optional Policy.HTTPRules for host. If no rules target host,
// it returns (nil, nil) with zero overhead.
func (p *Policy) CheckL7(host string, r *http.Request) ([]string, error) {
	if len(p.HTTPRules) == 0 {
		return nil, nil
	}
	normHost, err := policy.Domain(host)
	if err != nil {
		return nil, errL7Denied
	}
	var matching []policy.HTTPRule
	for _, rule := range p.HTTPRules {
		if rule.Host == normHost {
			matching = append(matching, rule)
		}
	}
	if len(matching) == 0 {
		return nil, nil
	}
	rawPath := r.URL.Path
	if rawPath == "" {
		rawPath = "/"
	}
	cleanPath := path.Clean(rawPath)
	if !strings.HasPrefix(cleanPath, "/") || strings.Contains(rawPath, "..") {
		p.emitAudit(normHost, r.Method, cleanPath, "deny", "invalid path")
		return nil, errL7Denied
	}
	method := strings.ToUpper(r.Method)
	for _, rule := range matching {
		if len(rule.Methods) > 0 && !slices.Contains(rule.Methods, method) {
			continue
		}
		if len(rule.PathPrefixes) > 0 {
			matched := false
			for _, pfx := range rule.PathPrefixes {
				if cleanPath == pfx || strings.HasPrefix(cleanPath, strings.TrimRight(pfx, "/")+"/") || pfx == "/" {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		p.emitAudit(normHost, method, cleanPath, "allow", "")
		return rule.RedactHeaders, nil
	}
	p.emitAudit(normHost, method, cleanPath, "deny", "method or path prefix denied")
	return nil, errL7Denied
}

func (p *Policy) emitAudit(host, method, reqPath, decision, reason string) {
	if p.Audit == nil {
		return
	}
	p.Audit(AuditEvent{
		Timestamp: time.Now().UTC(),
		Host:      host,
		Method:    method,
		Path:      reqPath,
		Decision:  decision,
		Reason:    reason,
	})
}
