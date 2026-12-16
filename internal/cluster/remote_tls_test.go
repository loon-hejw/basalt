package cluster

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/tracecontext"
)

func TestRemoteTLSIdentity(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ ca, name string }{{"", ""}, {ca, controllerName}} {
		r, err := OpenRemote(driver.Container, srv.URL, "token", TLSFiles{CA: tc.ca})
		if err != nil {
			t.Fatal(err)
		}
		var transport *http.Transport
		if tt, ok := r.http.Transport.(tracecontext.Transport); ok {
			transport = tt.Base.(*http.Transport)
		} else {
			transport = r.http.Transport.(*http.Transport)
		}
		if got := transport.TLSClientConfig.ServerName; got != tc.name {
			t.Fatalf("CA %q: server name %q, want %q", tc.ca, got, tc.name)
		}
		if tc.ca == "" {
			// Supply the temporary server's trust anchor and exercise URL hostname verification.
			transport.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
			resp, err := r.http.Get(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}
		r.Close()
	}
}
