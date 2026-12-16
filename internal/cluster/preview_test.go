package cluster

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/preview"
)

const previewID = "aaaaaaaaaaaabbbbbbbbbbbb"

type previewStore struct {
	taskStore
	mu sync.Mutex
	t  Task
}

func (s *previewStore) owned(_ context.Context, p Principal, key string) (Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.t.ID != key || s.t.Tenant != p.Tenant || s.t.Owner != p.Owner {
		return Task{}, taskProblem(missing, "sandbox not found")
	}
	return s.t, nil
}
func (s *previewStore) touch(context.Context, string, bool) error { return nil }
func (s *previewStore) action(_ context.Context, _ Principal, _, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.t.State = "stopped"
	return nil
}

type previewTransport func(*http.Request) (*http.Response, error)

func (f previewTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func previewFixture(t *testing.T, port string) (*server, *previewStore) {
	t.Helper()
	key := filepath.Join(t.TempDir(), "preview.key")
	if err := os.WriteFile(key, []byte(strings.Repeat("k", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	g, err := preview.Open(preview.Config{ControlOrigin: "https://control.example.test" + port, Domain: "apps.preview.test" + port, SigningKeyFile: key})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	store := &previewStore{t: Task{ID: previewID, State: "running", Node: "node", Tenant: "red", Owner: "alice", Ready: &now,
		Spec: Spec{Kind: "session", Policy: &policy.Policy{Version: 1, AllowPreviewPorts: []int{8080}}}}}
	cfg := ServerConfig{Workers: map[string]string{"node": "https://worker.test"}, Credentials: map[string]Principal{}, IdentityProxies: []string{"identity.test"}}
	for _, pair := range [][2]string{{"red", "alice"}, {"red", "bob"}, {"blue", "alice"}} {
		h := sha256.Sum256([]byte(pair[0] + "-" + pair[1]))
		cfg.Credentials[hex.EncodeToString(h[:])] = Principal{Tenant: pair[0], Owner: pair[1], Permissions: []string{permissionExecute, permissionManage}}
	}
	app := previewTransport(func(r *http.Request) (*http.Response, error) {
		for _, name := range []string{"Authorization", preview.TenantHeader, preview.OwnerHeader, preview.PathHeader, "X-Basalt-Owner", "X-Forwarded-Host"} {
			if r.Header.Get(name) != "" {
				t.Errorf("app received control header %s", name)
			}
		}
		if strings.Contains(r.Header.Get("Cookie"), preview.CookiePrefix) || r.Host != "127.0.0.1:8080" {
			t.Errorf("invalid app cookie or host")
		}
		w := httptest.NewRecorder()
		w.Header().Set("X-Basalt-Owner", "from-app")
		w.Header().Add("Set-Cookie", "app=ok; Domain=apps.preview.test; Path=/")
		w.Header().Add("Set-Cookie", preview.CookiePrefix+"Session=forged; Secure; Path=/")
		if r.URL.Path == "/asset.js" {
			if r.URL.Query().Get("v") != "1" {
				t.Error("asset query lost")
			}
			w.Header().Set("Content-Type", "text/javascript")
			fmt.Fprint(w, "document.querySelector('output').textContent='asset loaded'")
		} else {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<output></output><script src='/asset.js?v=1'></script>")
		}
		return w.Result(), nil
	})
	worker := previewTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/internal/preview/microvm/"+previewID+"/8080" || r.Header.Get(preview.TenantHeader) != "red" || r.Header.Get(preview.OwnerHeader) != "alice" {
			t.Errorf("worker routing or authorization mismatch")
		}
		w := httptest.NewRecorder()
		if r.Method == http.MethodHead && r.Header.Get(preview.ProbeHeader) == "1" {
			w.Header().Set(preview.ProbeHeader, "1")
			w.WriteHeader(http.StatusNoContent)
			return w.Result(), nil
		}
		preview.Forward(w, r, app, url.URL{Scheme: "http", Host: "127.0.0.1:8080"}, r.Header.Get(preview.PathHeader), "", "", true)
		return w.Result(), nil
	})
	s := &server{preview: g, store: store, cfg: cfg, clients: map[string]*http.Client{"node": {Transport: worker}}}
	s.reportChanged("node", Report{Backends: map[string]Offer{"microvm": {Preview: true}}})
	return s, store
}

func TestPreviewBrowserGrant(t *testing.T) {
	s, store := previewFixture(t, "")
	handler := s.routes()
	control := s.preview.Control.String()
	app := "https://" + s.preview.Host(previewID, 8080)
	entry := control + "/v1/sandboxes/" + previewID + "/preview/"
	do := func(r *http.Request, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d, want %d: %s", r.Method, r.URL.Path, w.Code, want, w.Body.String())
		}
		return w
	}
	for _, tc := range []struct {
		token, port string
		want        int
	}{
		{"red-alice", "8080", 200}, {"red-bob", "8080", 403}, {"blue-alice", "8080", 403}, {"red-alice", "3128", 403}, {"red-alice", "9999", 403}, {"", "8080", 401},
	} {
		r := httptest.NewRequest("POST", entry+tc.port, nil)
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		do(r, tc.want)
	}
	enter := httptest.NewRequest("GET", entry+"8080/a%2Fb?x=1", nil)
	begin := httptest.NewRequest("GET", do(enter, 303).Header().Get("Location"), nil)
	begin.Header.Set("Accept", "text/html")
	w := do(begin, 303)
	login, nonce := w.Header().Get("Location"), w.Result().Cookies()[0]
	// Existing deployments can authenticate this request at their mTLS gateway.
	proxyRequest := httptest.NewRequest("GET", login, nil)
	proxyRequest.TLS.VerifiedChains = [][]*x509.Certificate{{{DNSNames: []string{"identity.test"}}}}
	proxyRequest.Header.Set("X-Basalt-Tenant", "red")
	proxyRequest.Header.Set("X-Basalt-Owner", "alice")
	proxyRequest.Header.Set("X-Basalt-Permissions", permissionExecute)
	do(proxyRequest, 303)
	do(httptest.NewRequest("GET", login, nil), 200)
	post := httptest.NewRequest("POST", login, strings.NewReader("token=red-alice"))
	post.Header.Set("Origin", control)
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	ticket := do(post, 303).Header().Get("Location")
	do(httptest.NewRequest("GET", ticket, nil), 403)
	exchange := httptest.NewRequest("GET", ticket, nil)
	exchange.AddCookie(nonce)
	w = do(exchange, 303)
	if loc := w.Header().Get("Location"); loc != app+"/a%2Fb?x=1" {
		t.Fatal(loc)
	}
	sessionCookie := w.Result().Cookies()[1]
	if !sessionCookie.HttpOnly || !sessionCookie.Secure || sessionCookie.Domain != "" {
		t.Fatal("unsafe session cookie")
	}
	request := func(method, path string) *http.Request {
		r := httptest.NewRequest(method, app+path, nil)
		r.AddCookie(sessionCookie)
		r.Header.Set("Authorization", "Bearer ignored")
		r.Header.Set("X-Basalt-Owner", "ignored")
		return r
	}
	w = do(request("GET", "/asset.js?v=1"), 200)
	if cookies := w.Result().Cookies(); len(cookies) != 1 || cookies[0].Name != "app" || cookies[0].Domain != "" || w.Header().Get("X-Basalt-Owner") != "" {
		t.Fatal("untrusted app response headers")
	}
	do(request("POST", "/"), 403)
	expired := httptest.NewRequest("GET", app+previewExchange+"?ticket="+s.preview.Sign(preview.Claims{Kind: "ticket", ID: previewID, Port: 8080, Expires: time.Now().Add(-time.Minute).Unix(), Challenge: preview.Challenge(nonce.Value)}), nil)
	expired.AddCookie(nonce)
	do(expired, 403)
	otherPort := httptest.NewRequest("GET", "https://"+s.preview.Host(previewID, 8081)+"/", nil)
	otherPort.AddCookie(sessionCookie)
	do(otherPort, 403)
	store.t.Deleting = true
	do(request("GET", "/"), 409)
	store.t.Deleting = false
	store.t.State = "stopped"
	do(request("GET", "/"), 409)
	store.t.State = "running"
	restarted := store.t.Ready.Add(time.Second)
	store.t.Ready = &restarted
	do(request("GET", "/"), 403)
	store.t.Owner = "new-owner"
	do(request("GET", "/"), 403)
}

func TestPreviewChromium(t *testing.T) {
	python := os.Getenv("BASALT_PREVIEW_BROWSER")
	if python == "" {
		t.Skip("set BASALT_PREVIEW_BROWSER to a Python interpreter with Playwright Chromium installed")
	}
	ts := httptest.NewUnstartedServer(nil)
	defer ts.Close()
	_, port, err := net.SplitHostPort(ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s, _ := previewFixture(t, ":"+port)
	ts.Config.Handler = s.routes()
	ts.StartTLS()
	spki := sha256.Sum256(ts.Certificate().RawSubjectPublicKeyInfo)
	cmd := exec.CommandContext(t.Context(), python, "testdata/preview_browser.py", s.preview.Control.String(), previewID, base64.StdEncoding.EncodeToString(spki[:]))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Chromium preview: %v: %s", err, out)
	}
}

func TestOldPreviewWorkerAndGuest(t *testing.T) {
	s, _ := previewFixture(t, "")
	req := httptest.NewRequest("POST", s.preview.Control.String()+"/v1/sandboxes/"+previewID+"/preview/8080", nil)
	req.Header.Set("Authorization", "Bearer red-alice")
	contacted := false
	s.clients["node"].Transport = previewTransport(func(*http.Request) (*http.Response, error) {
		contacted = true
		w := httptest.NewRecorder()
		w.WriteHeader(http.StatusConflict)
		return w.Result(), nil
	})
	for _, supports := range []bool{false, true} {
		s.reportChanged("node", Report{Backends: map[string]Offer{"microvm": {Preview: supports}}})
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, req)
		if w.Code != http.StatusConflict || contacted != supports {
			t.Fatalf("advertised %v, contacted %v, status %d", supports, contacted, w.Code)
		}
	}
}
