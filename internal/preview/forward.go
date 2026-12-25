// Package preview forwards HTTP to a policy-approved application port.
package preview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
)

const (
	PathHeader      = "X-Basalt-Preview-Path"
	ProbeHeader     = "X-Basalt-Preview"
	TenantHeader    = "X-Basalt-Preview-Tenant"
	OwnerHeader     = "X-Basalt-Preview-Owner"
	CookiePrefix    = "__Host-Basalt-Preview-"
	maxCDPJSONBytes = 2 << 20
)

type ForwardOptions struct {
	RewriteCDP   bool
	PublicHost   string
	PublicScheme string
}

// Transport opens a fresh connection inside the chosen sandbox for each request.
func Transport(dial func(context.Context) (net.Conn, error)) *http.Transport {
	return &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }}
}

// Forward uses a trusted destination and keeps the application's escaped path and query separate.
func Forward(w http.ResponseWriter, r *http.Request, transport http.RoundTripper, destination url.URL, appPath, tenant, owner string, toApp bool) {
	ForwardWithOptions(w, r, transport, destination, appPath, tenant, owner, toApp, ForwardOptions{})
}

// ForwardWithOptions forwards HTTP/WebSocket traffic to a preview port with optional protocol adapters.
func ForwardWithOptions(w http.ResponseWriter, r *http.Request, transport http.RoundTripper, destination url.URL, appPath, tenant, owner string, toApp bool, opts ForwardOptions) {
	path, err := url.PathUnescape(appPath)
	if err != nil || !strings.HasPrefix(path, "/") {
		http.Error(w, "invalid preview request path", http.StatusBadRequest)
		return
	}
	(&httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := pr.Out
			out.URL.Scheme, out.URL.Host, out.Host = destination.Scheme, destination.Host, destination.Host
			out.URL.Path, out.URL.RawPath, out.URL.RawQuery = destination.Path, "", r.URL.RawQuery
			for key := range out.Header {
				lower := strings.ToLower(key)
				if lower == "authorization" || lower == "proxy-authorization" || lower == "forwarded" || strings.HasPrefix(lower, "x-forwarded-") || strings.HasPrefix(lower, "x-basalt-") {
					out.Header.Del(key)
				}
			}
			cookies := out.Cookies()
			out.Header.Del("Cookie")
			for _, c := range cookies {
				if !strings.HasPrefix(c.Name, CookiePrefix) {
					out.AddCookie(c)
				}
			}
			if toApp {
				out.URL.Path, out.URL.RawPath = path, appPath
			} else {
				out.Header.Set(PathHeader, appPath)
				out.Header.Set(TenantHeader, tenant)
				out.Header.Set(OwnerHeader, owner)
			}
		},
		ModifyResponse: func(res *http.Response) error {
			for key := range res.Header {
				if strings.HasPrefix(strings.ToLower(key), "x-basalt-") {
					res.Header.Del(key)
				}
			}
			cookies := res.Cookies()
			res.Header.Del("Set-Cookie")
			for _, c := range cookies {
				if !strings.HasPrefix(c.Name, CookiePrefix) {
					c.Domain = ""
					res.Header.Add("Set-Cookie", c.String())
				}
			}
			res.Header.Set("Cache-Control", "private, no-store")
			res.Header.Set("Referrer-Policy", "same-origin")
			res.Header.Del("Alt-Svc")
			res.Header.Del("Clear-Site-Data")
			return maybeRewriteCDPResponse(res, path, opts)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				http.Error(w, "preview application unavailable", http.StatusBadGateway)
			}
		},
	}).ServeHTTP(w, r)
}

func RewriteCDPJSON(raw []byte, publicScheme, publicHost string) ([]byte, bool) {
	var payload any
	if publicHost == "" || len(raw) == 0 || json.Unmarshal(raw, &payload) != nil {
		return raw, false
	}
	wsScheme := "ws"
	if strings.EqualFold(publicScheme, "https") || strings.EqualFold(publicScheme, "wss") {
		wsScheme = "wss"
	}
	changed := false
	rewriteVal := func(v string) string {
		if strings.HasPrefix(v, "ws://127.0.0.1:") || strings.HasPrefix(v, "ws://localhost:") {
			if u, err := url.Parse(v); err == nil {
				u.Scheme, u.Host, changed = wsScheme, publicHost, true
				return u.String()
			}
		}
		for _, prefix := range []string{"ws=127.0.0.1:", "ws=localhost:"} {
			if idx := strings.Index(v, prefix); idx >= 0 {
				rest, suffix := v[idx+len(prefix):], ""
				if slash := strings.IndexAny(rest, "/&"); slash >= 0 {
					suffix = rest[slash:]
				}
				v, changed = v[:idx]+wsScheme+"="+publicHost+suffix, true
			}
		}
		return v
	}
	var walk func(any) any
	walk = func(node any) any {
		switch x := node.(type) {
		case map[string]any:
			for k, val := range x {
				if s, ok := val.(string); ok && (k == "webSocketDebuggerUrl" || k == "devtoolsFrontendUrl" || k == "devtoolsFrontendUrlCompat") {
					x[k] = rewriteVal(s)
				} else if !ok {
					x[k] = walk(val)
				}
			}
		case []any:
			for i, elem := range x {
				x[i] = walk(elem)
			}
		}
		return node
	}
	if rewritten := walk(payload); changed {
		if out, err := json.Marshal(rewritten); err == nil {
			return out, true
		}
	}
	return raw, false
}

func maybeRewriteCDPResponse(res *http.Response, appPath string, opts ForwardOptions) error {
	switch strings.TrimSuffix(appPath, "/") {
	case "/json", "/json/version", "/json/list", "/json/new":
	default:
		return nil
	}
	if !opts.RewriteCDP || opts.PublicHost == "" || res.StatusCode != http.StatusOK || res.Body == nil {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxCDPJSONBytes+1))
	_ = res.Body.Close()
	if err != nil {
		return err
	}
	if len(body) > maxCDPJSONBytes {
		res.Body = io.NopCloser(bytes.NewReader(body))
		return nil
	}
	rewritten, changed := RewriteCDPJSON(body, opts.PublicScheme, opts.PublicHost)
	res.Body = io.NopCloser(bytes.NewReader(rewritten))
	if changed {
		res.ContentLength = int64(len(rewritten))
		res.Header.Set("Content-Length", strconv.Itoa(len(rewritten)))
		res.Header.Del("Content-Encoding")
	}
	return nil
}
