package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/policy"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestPublicDestinationsAndProxyDenies(t *testing.T) {
	deny := []netip.Prefix{netip.MustParsePrefix("8.8.8.8/32")}
	for _, s := range []string{"0.0.0.0", "127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "::1", "fe80::1", "fc00::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "2002:7f00:1::", "8.8.8.8"} {
		if public(netip.MustParseAddr(s), deny) {
			t.Error("unexpected public address", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !public(netip.MustParseAddr(s), deny) {
			t.Error("expected public destination", s)
		}
	}
	for _, tc := range [][2]string{{"GET", "http://127.0.0.1/"}, {"GET", "http://example.com:8080/"}, {"CONNECT", "127.0.0.1:443"}, {"CONNECT", "example.com:22"}} {
		w := httptest.NewRecorder()
		(&Policy{}).ServeHTTP(w, httptest.NewRequest(tc[0], tc[1], nil))
		if w.Code != 403 {
			t.Errorf("%v: status %d", tc, w.Code)
		}
	}
}

func TestNewDialRefreshesProtectedAddresses(t *testing.T) {
	ip := netip.MustParseAddr("8.8.8.8")
	var queries, interfaces int
	p := Policy{
		Protected: []string{"storage.test"},
		Lookup: func(_ context.Context, _, name string) ([]netip.Addr, error) {
			if name == "storage.test" {
				queries++
			}
			return []netip.Addr{ip}, nil
		},
		InterfaceAddrs: func() ([]net.Addr, error) { interfaces++; return nil, nil },
	}
	for range 2 {
		if _, err := p.dial(t.Context(), "tcp", "destination.test:443"); !errors.Is(err, errDenied) {
			t.Fatalf("unapproved destination: %v", err)
		}
	}
	if queries != 2 || interfaces != 2 {
		t.Errorf("protected lookups=%d interface scans=%d", queries, interfaces)
	}
}

func TestBoundTLSCredentials(t *testing.T) {
	const secret = "example-only-host-value"
	dir := t.TempDir()
	file := filepath.Join(dir, "value")
	must(t, os.WriteFile(file, []byte(secret), 0600))
	data, _ := json.Marshal([]Credential{
		{Name: "TOKEN", Tenant: "tenant", Owner: "owner", Host: "api.example.com", File: file, Scheme: "bearer"},
		{Name: "TOKEN", Tenant: "tenant", Owner: "owner", Host: "api.example.com", File: file, Scheme: "basic"},
	})
	catalog := filepath.Join(dir, "credentials")
	must(t, os.WriteFile(catalog, data, 0600))
	t.Setenv("BASALT_CREDENTIALS", catalog)
	restriction := &policy.Policy{Version: 1, Network: "egress", AllowDomains: []string{"api.example.com"}, Secrets: []string{"TOKEN"}}
	p := new(Policy)
	if _, err := p.Configure(restriction, "tenant", "another"); err == nil {
		t.Fatal("unexpected foreign credential binding")
	}
	ca, err := p.Configure(restriction, "tenant", "owner")
	must(t, err)
	cert, _ := pem.Decode(ca)
	if cert == nil {
		t.Fatal("missing CA certificate")
	}
	issuer, err := x509.ParseCertificate(cert.Bytes)
	must(t, err)
	if !issuer.PermittedDNSDomainsCritical || !slices.Equal(issuer.PermittedDNSDomains, []string{"api.example.com"}) {
		t.Fatal("issuer missing credential domain constraint")
	}
	origins := make(chan string, 3)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := r.Header.Get("Authorization")
		if u, pw, ok := r.BasicAuth(); ok {
			v = u + ":" + pw
		}
		origins <- v
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://other.example.com/private", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "accepted")
	}))
	defer upstream.Close()
	p.once.Do(func() {
		p.transport = upstream.Client().Transport.(*http.Transport).Clone()
		p.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
		}
		p.transport.TLSClientConfig.ServerName = upstream.Certificate().DNSNames[0]
	})
	proxy := httptest.NewServer(p)
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("missing sandbox CA")
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: roots}}
	cl := http.Client{Transport: transport}
	defer transport.CloseIdleConnections()
	for _, auth := range []string{"bearer", "basic", "basic-user", "redirect"} {
		req, _ := http.NewRequest("GET", "https://api.example.com/"+auth, nil)
		want := "Bearer " + secret
		switch auth {
		case "basic":
			req.SetBasicAuth("git", "BASALT_SECRET_TOKEN")
			want = "git:" + secret
		case "basic-user":
			req.SetBasicAuth("BASALT_SECRET_TOKEN", "")
			want = secret + ":"
		default:
			req.Header.Set("Authorization", "Bearer BASALT_SECRET_TOKEN")
		}
		res, err := cl.Do(req)
		if auth == "redirect" {
			if err == nil {
				res.Body.Close()
				t.Fatal("foreign redirect was allowed")
			}
		} else {
			must(t, err)
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || string(body) != "accepted" {
				t.Fatal(string(body), err)
			}
		}
		if got := <-origins; got != want {
			t.Errorf("%s received unexpected authorization", auth)
		}
	}
	req, err := http.NewRequest(http.MethodGet, "https://api.example.com/host-binding", nil)
	must(t, err)
	req.Host = "other.example.com"
	req.Header.Set("Authorization", "Bearer BASALT_SECRET_TOKEN")
	res, err := cl.Do(req)
	must(t, err)
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("mismatched host returned %d", res.StatusCode)
	}
	wrongSNI := transport.Clone()
	wrongSNI.TLSClientConfig.ServerName = "other.example.com"
	defer wrongSNI.CloseIdleConnections()
	if res, err := (&http.Client{Transport: wrongSNI}).Get("https://api.example.com/sni-binding"); err == nil {
		res.Body.Close()
		t.Fatal("TLS accepted mismatched SNI")
	}
	res, err = cl.Get("http://other.example.com/unlisted")
	must(t, err)
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden || len(origins) != 0 {
		t.Fatal("unlisted destination reached upstream")
	}
	if env := strings.Join(restriction.TrustEnv(nil, "/run/ca.pem"), "\n"); strings.Contains(env, secret) || !strings.Contains(env, "TOKEN=BASALT_SECRET_TOKEN") {
		t.Fatal("unexpected sandbox credential environment")
	}
}

func TestL7CheckAndVaultProvider(t *testing.T) {
	var events []AuditEvent
	spec := &policy.Policy{
		Version: 1, Network: "egress", AllowDomains: []string{"api.example.com"},
		HTTPRules: []policy.HTTPRule{{Host: "api.example.com", Methods: []string{"GET", "POST"}, PathPrefixes: []string{"/v1/models"}, RedactHeaders: []string{"X-Internal-Token"}}},
	}
	must(t, spec.Normalize())
	p := &Policy{Audit: func(e AuditEvent) { events = append(events, e) }}
	if ca, err := p.Configure(spec, "acme", "alice"); err != nil || len(ca) == 0 {
		t.Fatalf("Configure: ca=%d err=%v", len(ca), err)
	}
	if redact, err := p.CheckL7("api.example.com", httptest.NewRequest(http.MethodGet, "https://api.example.com/v1/models/gpt", nil)); err != nil || !slices.Equal(redact, []string{"X-Internal-Token"}) {
		t.Fatalf("allow: redact=%v err=%v", redact, err)
	}
	for _, tc := range [][2]string{{http.MethodDelete, "/v1/models/gpt"}, {http.MethodGet, "/v1/admin"}, {http.MethodGet, "/v1/models/../admin"}} {
		if _, err := p.CheckL7("api.example.com", httptest.NewRequest(tc[0], "https://api.example.com"+tc[1], nil)); err == nil {
			t.Fatalf("expected %v denied", tc)
		}
	}
	if len(events) != 4 || events[0].Decision != "allow" || events[1].Decision != "deny" || events[2].Decision != "deny" || events[3].Decision != "deny" {
		t.Fatalf("unexpected audit events: %+v", events)
	}
	vSpec := &policy.Policy{Version: 1, Network: "egress", AllowDomains: []string{"api.example.com"}, Secrets: []string{"API_KEY"}}
	must(t, vSpec.Normalize())
	vp := &Policy{Provider: &HTTPVaultProvider{
		BaseURL: "https://vault.internal", Token: "vault-root-token",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Bearer vault-root-token" || r.URL.Path != "/v1/credentials/issue" {
				t.Errorf("unexpected vault request: %s %s", r.Method, r.URL)
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewBufferString(`[{"name":"API_KEY","host":"api.example.com","header":"Authorization","scheme":"bearer","value":"short-lived-secret"}]`))}, nil
		})},
	}}
	if ca, err := vp.Configure(vSpec, "acme", "alice"); err != nil || len(ca) == 0 || len(vp.broker.hosts["api.example.com"]) != 1 || vp.broker.hosts["api.example.com"][0].value != "short-lived-secret" {
		t.Fatalf("vault Configure: ca=%d err=%v hosts=%+v", len(ca), err, vp.broker)
	}
}

func TestUpstreamProxyAntiSSRFAndConnectHandshake(t *testing.T) {
	dialCalled := false
	p := &Policy{
		Allowed: []string{"example.com", "metadata.local"},
		Lookup: func(_ context.Context, _, host string) ([]netip.Addr, error) {
			if host == "metadata.local" {
				return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		InterfaceAddrs: func() ([]net.Addr, error) { return nil, nil },
		Upstream:       &UpstreamProxy{Scheme: "http", Addr: "proxy.internal:8080", Dial: func(context.Context, string, string) (net.Conn, error) { dialCalled = true; return nil, errors.New("unexpected") }},
	}
	for _, target := range []string{"evil.example:443", "metadata.local:443"} {
		if _, err := p.dial(t.Context(), "tcp", target); !errors.Is(err, errDenied) || dialCalled {
			t.Fatalf("%s: err=%v dialCalled=%v", target, err, dialCalled)
		}
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user1:pass1"))
	var gotRequest string
	p.Upstream = &UpstreamProxy{
		Scheme: "http", Addr: "proxy.internal:8080", Username: "user1", Password: "pass1",
		Dial: func(context.Context, string, string) (net.Conn, error) {
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				br := bufio.NewReader(serverConn)
				var lines []string
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					lines = append(lines, line)
					if line == "\r\n" {
						break
					}
				}
				gotRequest = strings.Join(lines, "")
				_, _ = io.WriteString(serverConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				if msg, err := br.ReadString('\n'); err == nil {
					_, _ = io.WriteString(serverConn, "echo:"+msg)
				}
			}()
			return clientConn, nil
		},
	}
	conn, err := p.dial(t.Context(), "tcp", "example.com:443")
	must(t, err)
	defer conn.Close()
	if !strings.Contains(gotRequest, "CONNECT example.com:443 HTTP/1.1") || !strings.Contains(gotRequest, "Proxy-Authorization: "+wantAuth) {
		t.Fatalf("unexpected CONNECT request: %q", gotRequest)
	}
	_, err = io.WriteString(conn, "ping\n")
	must(t, err)
	if reply, err := bufio.NewReader(conn).ReadString('\n'); err != nil || reply != "echo:ping\n" {
		t.Fatalf("unexpected reply: %q err=%v", reply, err)
	}
}
