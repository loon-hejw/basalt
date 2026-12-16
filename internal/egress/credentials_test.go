package egress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hejw/basalt/internal/policy"
)

func TestBoundTLSCredentials(t *testing.T) {
	secret := "example-only-host-value"
	dir := t.TempDir()
	file := filepath.Join(dir, "value")
	if err := os.WriteFile(file, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	entries := []Credential{{Name: "TOKEN", Tenant: "tenant", Owner: "owner", Host: "api.example.com", File: file, Scheme: "bearer"}, {Name: "TOKEN", Tenant: "tenant", Owner: "owner", Host: "api.example.com", File: file, Scheme: "basic"}}
	data, _ := json.Marshal(entries)
	catalog := filepath.Join(dir, "credentials")
	if err := os.WriteFile(catalog, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BASALT_CREDENTIALS", catalog)
	restriction := &policy.Policy{Version: 1, Network: "egress", AllowDomains: []string{"api.example.com"}, Secrets: []string{"TOKEN"}}
	p := new(Policy)
	if _, err := p.Configure(restriction, "tenant", "another"); err == nil {
		t.Fatal("unexpected foreign credential binding")
	}
	ca, err := p.Configure(restriction, "tenant", "owner")
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := pem.Decode(ca)
	if cert == nil {
		t.Fatal("missing CA certificate")
	}
	issuer, err := x509.ParseCertificate(cert.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !issuer.PermittedDNSDomainsCritical || !slices.Equal(issuer.PermittedDNSDomains, []string{"api.example.com"}) {
		t.Fatal("issuer is missing its credential domain constraint")
	}
	origins := make(chan string, 3)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := r.Header.Get("Authorization")
		if u, p, ok := r.BasicAuth(); ok {
			v = u + ":" + p
		}
		origins <- v
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://other.example.com/private", http.StatusFound)
			return
		}
		io.WriteString(w, "accepted")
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
		if auth == "basic" {
			req.SetBasicAuth("git", "BASALT_SECRET_TOKEN")
			want = "git:" + secret
		} else if auth == "basic-user" {
			req.SetBasicAuth("BASALT_SECRET_TOKEN", "")
			want = secret + ":"
		} else {
			req.Header.Set("Authorization", "Bearer BASALT_SECRET_TOKEN")
		}
		res, err := cl.Do(req)
		if auth == "redirect" {
			if err == nil {
				res.Body.Close()
				t.Fatal("foreign redirect was allowed")
			}
		} else {
			if err != nil {
				t.Fatal(err)
			}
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
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "other.example.com"
	req.Header.Set("Authorization", "Bearer BASALT_SECRET_TOKEN")
	res, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("mismatched request host returned %d", res.StatusCode)
	}
	wrongSNI := transport.Clone()
	wrongSNI.TLSClientConfig.ServerName = "other.example.com"
	defer wrongSNI.CloseIdleConnections()
	if res, err := (&http.Client{Transport: wrongSNI}).Get("https://api.example.com/sni-binding"); err == nil {
		res.Body.Close()
		t.Fatal("TLS accepted mismatched SNI")
	}
	res, err = cl.Get("http://other.example.com/unlisted")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden || len(origins) != 0 {
		t.Fatal("unlisted destination reached upstream")
	}
	env := strings.Join(restriction.TrustEnv(nil, "/run/ca.pem"), "\n")
	if strings.Contains(env, secret) || !strings.Contains(env, "TOKEN=BASALT_SECRET_TOKEN") {
		t.Fatal("unexpected sandbox credential environment")
	}
}
