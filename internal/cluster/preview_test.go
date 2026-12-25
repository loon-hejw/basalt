package cluster

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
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
	must(t, os.WriteFile(key, []byte(strings.Repeat("k", 32)), 0600))
	g := mustVal(preview.Open(preview.Config{ControlOrigin: "https://control.example.test" + port, Domain: "apps.preview.test" + port, SigningKeyFile: key}))(t)
	now := time.Now()
	st := &previewStore{t: Task{ID: previewID, State: "running", Node: "node", Tenant: "red", Owner: "alice", Ready: &now,
		Spec: Spec{Kind: "session", Policy: &policy.Policy{Version: 1, AllowPreviewPorts: []int{8080}}}}}
	cfg := ServerConfig{
		Workers: map[string]string{"node": "https://worker.test"}, IdentityProxies: []string{"identity.test"},
		Credentials: makeCreds(map[string]Principal{
			"red-alice":  {Tenant: "red", Owner: "alice", Permissions: []string{permissionExecute, permissionManage}},
			"red-bob":    {Tenant: "red", Owner: "bob", Permissions: []string{permissionExecute, permissionManage}},
			"blue-alice": {Tenant: "blue", Owner: "alice", Permissions: []string{permissionExecute, permissionManage}},
		}),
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
	s := &server{preview: g, store: st, cfg: cfg, clients: map[string]*http.Client{"node": {Transport: worker}}}
	s.reportChanged("node", Report{Backends: map[string]Offer{"microvm": {Preview: true}}})
	return s, st
}

func TestPreviewBrowserGrant(t *testing.T) {
	s, st := previewFixture(t, "")
	handler, control := s.routes(), s.preview.Control.String()
	app, entry := "https://"+s.preview.Host(previewID, 8080), control+"/v1/sandboxes/"+previewID+"/preview/"
	do := func(r *http.Request, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		check(t, w.Code == want, r.Method, r.URL.Path, w.Code, "want", want, w.Body.String())
		return w
	}
	for _, tc := range []struct {
		token, port string
		want        int
	}{
		{"red-alice", "8080", 200}, {"red-bob", "8080", 403}, {"blue-alice", "8080", 403}, {"red-alice", "3128", 403}, {"red-alice", "9999", 403}, {"", "8080", 401},
	} {
		check(t, doAuthReq(handler, "POST", entry+tc.port, tc.token, nil).Code == tc.want, tc)
	}
	begin := httptest.NewRequest("GET", do(httptest.NewRequest("GET", entry+"8080/a%2Fb?x=1", nil), 303).Header().Get("Location"), nil)
	begin.Header.Set("Accept", "text/html")
	w := do(begin, 303)
	login, nonce := w.Header().Get("Location"), w.Result().Cookies()[0]
	proxyReq := httptest.NewRequest("GET", login, nil)
	proxyReq.TLS.VerifiedChains = [][]*x509.Certificate{{{DNSNames: []string{"identity.test"}}}}
	proxyReq.Header.Set("X-Basalt-Tenant", "red")
	proxyReq.Header.Set("X-Basalt-Owner", "alice")
	proxyReq.Header.Set("X-Basalt-Permissions", permissionExecute)
	do(proxyReq, 303)
	do(httptest.NewRequest("GET", login, nil), 200)
	post := httptest.NewRequest("POST", login, strings.NewReader("token=red-alice"))
	post.Header.Set("Origin", control)
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	ticket := do(post, 303).Header().Get("Location")
	do(httptest.NewRequest("GET", ticket, nil), 403)
	exchange := httptest.NewRequest("GET", ticket, nil)
	exchange.AddCookie(nonce)
	w = do(exchange, 303)
	check(t, w.Header().Get("Location") == app+"/a%2Fb?x=1", w.Header().Get("Location"))
	sessionCookie := w.Result().Cookies()[1]
	check(t, sessionCookie.HttpOnly && sessionCookie.Secure && sessionCookie.Domain == "", "unsafe session cookie")
	request := func(method, path string) *http.Request {
		r := httptest.NewRequest(method, app+path, nil)
		r.AddCookie(sessionCookie)
		r.Header.Set("Authorization", "Bearer ignored")
		r.Header.Set("X-Basalt-Owner", "ignored")
		return r
	}
	w = do(request("GET", "/asset.js?v=1"), 200)
	cookies := w.Result().Cookies()
	check(t, len(cookies) == 1 && cookies[0].Name == "app" && cookies[0].Domain == "" && w.Header().Get("X-Basalt-Owner") == "", "untrusted app response headers")
	do(request("POST", "/"), 403)
	expired := httptest.NewRequest("GET", app+previewExchange+"?ticket="+s.preview.Sign(preview.Claims{Kind: "ticket", ID: previewID, Port: 8080, Expires: time.Now().Add(-time.Minute).Unix(), Challenge: preview.Challenge(nonce.Value)}), nil)
	expired.AddCookie(nonce)
	do(expired, 403)
	otherPort := httptest.NewRequest("GET", "https://"+s.preview.Host(previewID, 8081)+"/", nil)
	otherPort.AddCookie(sessionCookie)
	do(otherPort, 403)
	st.t.Deleting = true
	do(request("GET", "/"), 409)
	st.t.Deleting, st.t.State = false, "stopped"
	do(request("GET", "/"), 409)
	restarted := st.t.Ready.Add(time.Second)
	st.t.State, st.t.Ready = "running", &restarted
	do(request("GET", "/"), 403)
	st.t.Owner = "new-owner"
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
	must(t, err)
	s, _ := previewFixture(t, ":"+port)
	ts.Config.Handler = s.routes()
	ts.StartTLS()
	spki := sha256.Sum256(ts.Certificate().RawSubjectPublicKeyInfo)
	out, err := exec.CommandContext(t.Context(), python, "testdata/preview_browser.py", s.preview.Control.String(), previewID, base64.StdEncoding.EncodeToString(spki[:])).CombinedOutput()
	check(t, err == nil, "Chromium preview:", err, string(out))
}

func TestOldPreviewWorkerAndGuest(t *testing.T) {
	s, _ := previewFixture(t, "")
	contacted := false
	s.clients["node"].Transport = previewTransport(func(*http.Request) (*http.Response, error) {
		contacted = true
		w := httptest.NewRecorder()
		w.WriteHeader(http.StatusConflict)
		return w.Result(), nil
	})
	for _, supports := range []bool{false, true} {
		s.reportChanged("node", Report{Backends: map[string]Offer{"microvm": {Preview: supports}}})
		w := doAuthReq(s.routes(), "POST", s.preview.Control.String()+"/v1/sandboxes/"+previewID+"/preview/8080", "red-alice", nil)
		check(t, w.Code == http.StatusConflict && contacted == supports, supports, contacted, w.Code)
	}
}
