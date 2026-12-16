// Package preview forwards HTTP to a policy-approved application port.
package preview

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

const (
	PathHeader   = "X-Basalt-Preview-Path"
	ProbeHeader  = "X-Basalt-Preview"
	TenantHeader = "X-Basalt-Preview-Tenant"
	OwnerHeader  = "X-Basalt-Preview-Owner"
	CookiePrefix = "__Host-Basalt-Preview-"
)

// Transport opens a fresh connection inside the chosen sandbox for each request.
func Transport(dial func(context.Context) (net.Conn, error)) *http.Transport {
	return &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dial(ctx)
	}}
}

// Forward uses a trusted destination and keeps the application's escaped path and
// query separate from the internal RPC route. Only the controller supplies identity.
func Forward(w http.ResponseWriter, r *http.Request, transport http.RoundTripper, destination url.URL, appPath, tenant, owner string, toApp bool) {
	path, err := url.PathUnescape(appPath)
	if err != nil || !strings.HasPrefix(path, "/") {
		http.Error(w, "invalid preview request path", http.StatusBadRequest)
		return
	}
	proxy := httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := pr.Out
			out.URL.Scheme, out.URL.Host, out.Host = destination.Scheme, destination.Host, destination.Host
			out.URL.Path, out.URL.RawPath = destination.Path, ""
			out.URL.RawQuery = r.URL.RawQuery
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
			for _, cookie := range cookies {
				if !strings.HasPrefix(cookie.Name, CookiePrefix) {
					cookie.Domain = "" // Isolate all app cookies to this sandbox and port.
					res.Header.Add("Set-Cookie", cookie.String())
				}
			}
			// Authentication pages and port contents must never share an HTTP cache.
			res.Header.Set("Cache-Control", "private, no-store")
			res.Header.Set("Referrer-Policy", "same-origin")
			res.Header.Del("Alt-Svc")
			res.Header.Del("Clear-Site-Data")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				http.Error(w, "preview application unavailable", http.StatusBadGateway)
			}
		},
	}
	proxy.ServeHTTP(w, r)
}
