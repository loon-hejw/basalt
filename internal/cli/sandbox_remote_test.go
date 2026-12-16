package cli

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/cluster"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
)

func cliController(t *testing.T, handler http.HandlerFunc) (address, ca string) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"basalt-server"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	ca = filepath.Join(t.TempDir(), "controller-ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	return server.URL, ca
}

func cliConfig(t *testing.T, cfg clientConfig) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "client.json")
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func invokeRemoteCLI(t *testing.T, cfg string, args ...string) (string, string, error) {
	t.Helper()
	cmd := NewRootCommand(t.TempDir())
	var out, diag bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&diag)
	cmd.SetArgs(append([]string{"sandbox", "--client-config", cfg}, args...))
	err := cmd.ExecuteContext(t.Context())
	return out.String(), diag.String(), err
}

func TestRemoteSandboxConnectionOptions(t *testing.T) {
	for _, env := range []string{"BASALT_SERVER", "BASALT_TOKEN", "BASALT_CA"} {
		t.Setenv(env, "")
	}
	auth := make(chan string, 4)
	address, ca := cliController(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/sandboxes" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		auth <- r.Header.Get("Authorization")
		io.WriteString(w, "[]")
	})
	good := cliConfig(t, clientConfig{Server: address, CA: ca, Token: "from-file"})
	stale := cliConfig(t, clientConfig{Server: "https://unused.invalid", CA: "missing.pem", Token: "old-token"})
	check := func(cfg, want string, args ...string) {
		t.Helper()
		out, diag, err := invokeRemoteCLI(t, cfg, append(args, "ps")...)
		if err != nil || out != "[]\n" || diag != "" {
			t.Fatalf("connection options: stdout=%q stderr=%q err=%v", out, diag, err)
		}
		select {
		case got := <-auth:
			if got != "Bearer "+want {
				t.Fatalf("authorization did not use the expected credential source")
			}
		default:
			t.Fatal("controller received no request")
		}
	}
	check(good, "from-file")
	t.Setenv("BASALT_SERVER", address)
	t.Setenv("BASALT_CA", ca)
	t.Setenv("BASALT_TOKEN", "from-env")
	check(stale, "from-env")
	t.Setenv("BASALT_SERVER", "https://unused.invalid")
	t.Setenv("BASALT_CA", "missing.pem")
	check(stale, "from-env", "--server="+address, "--ca", ca)
	if err := os.Chmod(good, 0640); err != nil {
		t.Fatal(err)
	}
	out, diag, err := invokeRemoteCLI(t, good, "--server", address, "--ca", ca, "ps")
	if err == nil || !strings.Contains(err.Error(), "0600") || out != "" || strings.Contains(diag+err.Error(), "from-file") || len(auth) != 0 {
		t.Fatalf("token-bearing shared configuration: stdout=%q stderr=%q err=%v", out, diag, err)
	}
}

func TestRemoteSandboxHonorsExplicitLocalDriver(t *testing.T) {
	t.Setenv("BASALT_SERVER", "https://configured.invalid")
	t.Setenv("BASALT_TOKEN", "remote")
	for _, args := range [][]string{{"fork", "--driver", "chosen-local-driver"}, {"merge", "--driver=chosen-local-driver"}} {
		cmd := NewRootCommand(t.TempDir())
		cmd.SetArgs(append([]string{"sandbox"}, append(args, "0123456789abcdef01234567")...))
		err := cmd.ExecuteContext(t.Context())
		if err == nil || !strings.Contains(err.Error(), "chosen-local-driver") {
			t.Fatalf("local driver selection for %v: %v", args, err)
		}
	}
}

func TestRemoteSandboxCommands(t *testing.T) {
	const sid = "0123456789abcdef01234567"
	const execID = "123456789abcdef012345678"
	const second = "23456789abcdef0123456789"
	for _, env := range []string{"BASALT_SERVER", "BASALT_TOKEN", "BASALT_CA"} {
		t.Setenv(env, "")
	}
	seenKeys := make(chan string, 3)
	large := workspace.Report{Status: "conflict", Base: "old", Revision: "new"}
	for i := 0; i < 500; i++ {
		large.Conflicts = append(large.Conflicts, fmt.Sprintf("src/components/file-%03d.go", i))
	}
	reports := []any{workspace.Report{Status: "stale_revision", Revision: "new"}, large, map[string]string{"error": "state conflict"}}
	replies := make(chan any, len(reports))
	for _, report := range reports {
		replies <- report
	}
	address, ca := cliController(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer command-token" {
			t.Errorf("missing controller authorization")
		}
		encode := json.NewEncoder(w)
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/sandboxclaims":
			var claim cluster.SandboxClaim
			if err := json.NewDecoder(r.Body).Decode(&claim); err != nil || claim.Template != "minimal" || claim.Workspace != "project" {
				t.Errorf("claim %+v, %v", claim, err)
			}
			seenKeys <- r.Header.Get("Idempotency-Key")
			w.WriteHeader(http.StatusAccepted)
			encode.Encode(map[string]string{"id": sid})
		case "POST /v1/sandboxes/" + sid + "/fork":
			var payload struct{ Count int }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Count != 2 {
				t.Errorf("fork %+v, %v", payload, err)
			}
			seenKeys <- r.Header.Get("Idempotency-Key")
			encode.Encode([]string{execID, second})
		case "GET /v1/sandboxes":
			if r.URL.Query().Get("after") == second {
				w.WriteHeader(http.StatusInternalServerError)
				io.WriteString(w, strings.Repeat("x", 10000))
				return
			}
			if r.URL.Query().Get("after") != sid {
				t.Errorf("list cursor %q", r.URL.RawQuery)
			}
			io.WriteString(w, "[]")
		case "POST /v1/sandboxes/" + sid + "/call":
			var req rpc.Request
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			var data any
			switch {
			case req.Op == rpc.OpLogs && req.Cursor == "":
				data = map[string]any{"entries": []map[string]string{{"id": execID}}, "next": execID}
			case req.Op == rpc.OpLogs && req.Cursor == execID:
				data = map[string]any{"entries": []map[string]string{{"id": second}}}
			case req.Op == rpc.OpLog && req.Path == second && req.Cursor == "":
				data = map[string]string{"stdout": "completed"}
			default:
				t.Errorf("unexpected log request %+v", req)
			}
			b, _ := json.Marshal(data)
			encode.Encode(rpc.Result{Data: b})
		case "POST /v1/sandboxes/" + sid + "/merge":
			w.WriteHeader(http.StatusConflict)
			select {
			case report := <-replies:
				encode.Encode(report)
			default:
				t.Error("extra merge")
			}
		case "POST /v1/sandboxes/" + sid + "/preview/8080":
			encode.Encode(map[string]string{"url": "https://preview.example/session"})
		case "DELETE /v1/sandboxclaims/" + sid:
			encode.Encode(map[string]string{"id": sid, "state": "deleted"})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	cfg := cliConfig(t, clientConfig{Server: address, CA: ca, Token: "command-token"})
	run := func(args ...string) (string, string) {
		t.Helper()
		out, diag, err := invokeRemoteCLI(t, cfg, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out, diag
	}
	out, diag := run("claim", "--workspace", "project", "minimal")
	key := strings.TrimPrefix(strings.TrimSpace(diag), "Idempotency-Key: ")
	if !id.Valid(key) || !strings.Contains(out, sid) {
		t.Fatalf("claim: stdout=%q stderr=%q", out, diag)
	}
	_, diag = run("claim", "--workspace", "project", "--idempotency-key", key, "minimal")
	if diag != "" {
		t.Fatalf("retry discarded its explicit key: %q", diag)
	}
	run("fork", "--count", "2", "--idempotency-key", "retry-fork", sid)
	if len(seenKeys) != 3 {
		t.Fatalf("expected three mutation requests, got %d", len(seenKeys))
	}
	if got := []string{<-seenKeys, <-seenKeys, <-seenKeys}; !reflect.DeepEqual(got, []string{key, key, "retry-fork"}) {
		t.Fatalf("idempotency keys %v", got)
	}
	run("ps", "--after", sid)
	out, _ = run("logs", sid)
	var page struct {
		Entries []rpc.LogEntry
		Next    string
	}
	if err := json.Unmarshal([]byte(out), &page); err != nil || page.Next != execID || len(page.Entries) != 1 || page.Entries[0].ID != execID {
		t.Fatalf("first log page: %s, %v", out, err)
	}
	out, _ = run("logs", "--after", page.Next, sid)
	page.Next = ""
	if err := json.Unmarshal([]byte(out), &page); err != nil || page.Next != "" || len(page.Entries) != 1 || page.Entries[0].ID != second {
		t.Fatalf("next log page: %s, %v", out, err)
	}
	out, _ = run("logs", sid, second)
	if strings.TrimSpace(out) != `{"stdout":"completed"}` {
		t.Fatalf("execution log: %s", out)
	}
	for _, want := range reports[:2] {
		out, _, err := invokeRemoteCLI(t, cfg, "merge", sid)
		var got workspace.Report
		if !errors.Is(err, exitStatus(2)) || json.Unmarshal([]byte(out), &got) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("merge conflict: exit %T, %d conflict paths, expected %d", err, len(got.Conflicts), len(want.(workspace.Report).Conflicts))
		}
	}
	out, _, err := invokeRemoteCLI(t, cfg, "merge", sid)
	var api *cluster.ControllerError
	if !errors.As(err, &api) || api.Status != http.StatusConflict || out != "" {
		t.Fatalf("ordinary lifecycle conflict became a workspace report: %q, %v", out, err)
	}
	_, _, err = invokeRemoteCLI(t, cfg, "ps", "--after", second)
	if !errors.As(err, &api) || api.Status != http.StatusInternalServerError || len(api.Body) != 8192 {
		t.Fatal("ordinary controller errors must remain bounded to 8 KiB")
	}
	out, _ = run("preview", sid, "8080")
	if out != "https://preview.example/session\n" {
		t.Fatalf("preview URL %q", out)
	}
	out, _ = run("release", sid)
	if !strings.Contains(out, "deleted") {
		t.Fatalf("release reply %q", out)
	}
}
