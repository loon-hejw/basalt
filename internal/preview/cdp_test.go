package preview

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRewriteCDPVersionAndList(t *testing.T) {
	out, changed := RewriteCDPJSON([]byte(`{"Browser":"Chrome/130.0","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/abc-123"}`), "https", "9222-sb1.preview.example")
	var got map[string]string
	if !changed || json.Unmarshal(out, &got) != nil || got["webSocketDebuggerUrl"] != "wss://9222-sb1.preview.example/devtools/browser/abc-123" {
		t.Fatalf("version rewrite: changed=%v out=%s", changed, out)
	}
	outList, changed := RewriteCDPJSON([]byte(`[{"id":"page1","webSocketDebuggerUrl":"ws://localhost:9222/devtools/page/page1","devtoolsFrontendUrl":"/devtools/inspector.html?ws=127.0.0.1:9222/devtools/page/page1"}]`), "https", "9222-sb1.preview.example")
	var pages []map[string]string
	if !changed || json.Unmarshal(outList, &pages) != nil || pages[0]["webSocketDebuggerUrl"] != "wss://9222-sb1.preview.example/devtools/page/page1" || !strings.Contains(pages[0]["devtoolsFrontendUrl"], "wss=9222-sb1.preview.example/devtools/page/page1") {
		t.Fatalf("list rewrite: changed=%v out=%s", changed, outList)
	}
}

func TestRewriteCDPMalformedJSONIsSafe(t *testing.T) {
	raw := []byte("{not-json")
	if out, changed := RewriteCDPJSON(raw, "https", "9222-sb1.preview.example"); changed || string(out) != string(raw) {
		t.Fatalf("expected malformed json untouched")
	}
}

func TestForwardWithOptionsRewritesCDPAndPreservesCookies(t *testing.T) {
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Host != "127.0.0.1:9222" || req.Header.Get("Authorization") != "" {
			t.Errorf("unexpected forwarded req host=%q auth=%q", req.Host, req.Header.Get("Authorization"))
		}
		body := `{"webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/xyz"}`
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": {"application/json"}, "Content-Length": {strconv.Itoa(len(body))}, "Set-Cookie": {"app=1; Domain=evil.com", CookiePrefix + "Session=hijack"}},
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
		}, nil
	})
	req := httptest.NewRequest(http.MethodGet, "https://9222-sb1.preview.example/json/version", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	ForwardWithOptions(rec, req, tr, url.URL{Scheme: "http", Host: "127.0.0.1:9222"}, "/json/version", "t1", "o1", true, ForwardOptions{RewriteCDP: true, PublicHost: "9222-sb1.preview.example", PublicScheme: "https"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "wss://9222-sb1.preview.example/devtools/browser/xyz") || rec.Header().Get("Content-Length") != strconv.Itoa(rec.Body.Len()) {
		t.Fatalf("status=%d cl=%s body=%s", rec.Code, rec.Header().Get("Content-Length"), rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if strings.HasPrefix(c.Name, CookiePrefix) || c.Domain != "" {
			t.Fatalf("bad cookie %+v", c)
		}
	}
}
