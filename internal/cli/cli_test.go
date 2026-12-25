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
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/cluster"
	"github.com/hejw/basalt/internal/console"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestValidateRunArgsAndFlags(t *testing.T) {
	if validateRunArgs(nil, "") == nil || validateRunArgs(nil, "nginx:latest") != nil || validateRunArgs([]string{"echo", "hi"}, "") != nil {
		t.Fatal("validateRunArgs mismatch")
	}
	runCmd, _, err := NewCIRootCommand(t.TempDir()).Find([]string{"container", "run"})
	must(t, err)
	if runCmd.Flags().Lookup("cap-add") == nil {
		t.Fatal("missing --cap-add flag")
	}
	if nf := runCmd.Flags().Lookup("network"); nf == nil || !strings.Contains(nf.Usage, "host") || !strings.Contains(nf.Usage, "macvlan") {
		t.Fatalf("unexpected --network flag: %+v", nf)
	}
	if runtime.GOOS != "linux" {
		return
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"host_publish", []string{"container", "run", "--network", "host", "-p", "8080:80", "--image", "alpine:3.20", "--", "/bin/true"}, "port publishing requires bridge networking"},
		{"priv_cap", []string{"container", "run", "--privileged", "--cap-add", "NET_ADMIN", "--", "/bin/true"}, "--cap-add cannot be combined with --privileged"},
		{"bad_cap", []string{"container", "run", "--cap-add", "SYS_ADMIN", "--image", "alpine:3.20", "--", "/bin/true"}, "unsupported Linux capability"},
		{"egress_cap", []string{"container", "run", "--network", "egress", "--cap-add", "NET_RAW", "--image", "alpine:3.20", "--", "/bin/true"}, "egress runs are foreground sandbox jobs"},
		{"macvlan_pub", []string{"container", "run", "--network", "macvlan:eth0,10.242.0.21/24", "-p", "8080:80", "--image", "alpine:3.20", "--", "/bin/true"}, "port publishing requires bridge networking"},
		{"macvlan_cidr", []string{"container", "run", "--network", "macvlan:eth0,not-a-cidr", "--image", "alpine:3.20", "--", "/bin/true"}, "invalid macvlan IPv4 CIDR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := NewCIRootCommand(t.TempDir())
			root.PersistentPreRunE = nil
			root.SetArgs(tc.args)
			if err := root.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("args %v: got %v, want %q", tc.args, err, tc.want)
			}
		})
	}
}

func TestSandboxFlagsAndStart(t *testing.T) {
	for _, args := range [][]string{{"--bogus"}, {"run", "--bogus"}, {"--driver", "microvm", "--bogus"}} {
		var diag bytes.Buffer
		err := sandboxDispatch(t.Context(), args, local.Options{VMConfig: filepath.Join(t.TempDir(), "missing.json")}, driver.JobIO{Stderr: &diag})
		if err == nil || !strings.Contains(err.Error(), "bogus") || (args[0] == "run" && !strings.Contains(diag.String(), "bogus")) {
			t.Fatalf("%v: diag=%q err=%v", args, diag.String(), err)
		}
	}
	for _, flag := range []string{"-h", "--help", "--storage=nfs", "--network=egress"} {
		var out bytes.Buffer
		err := sandboxDispatch(t.Context(), []string{"--driver", "microvm", "start", flag}, local.Options{VMConfig: filepath.Join(t.TempDir(), "missing")}, driver.JobIO{Stderr: &out})
		if flag == "-h" || flag == "--help" {
			if err != nil || !strings.Contains(out.String(), "-network") {
				t.Fatal(flag, out.String(), err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "one task ID") {
			t.Fatal(flag, err)
		}
	}
}

func cliController(t *testing.T, handler http.HandlerFunc) (address, ca string) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	now := time.Now()
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"basalt-server"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	must(t, err)
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	ca = filepath.Join(t.TempDir(), "controller-ca.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	return srv.URL, ca
}

func cliConfig(t *testing.T, cfg clientConfig) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "client.json")
	data, err := json.Marshal(cfg)
	must(t, err)
	must(t, os.WriteFile(path, data, 0600))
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

func TestRemoteSandboxConnectionAndLocalDriver(t *testing.T) {
	for _, env := range []string{"BASALT_SERVER", "BASALT_TOKEN", "BASALT_CA"} {
		t.Setenv(env, "")
	}
	auth := make(chan string, 4)
	address, ca := cliController(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/sandboxes" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		auth <- r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "[]")
	})
	good := cliConfig(t, clientConfig{Server: address, CA: ca, Token: "from-file"})
	stale := cliConfig(t, clientConfig{Server: "https://unused.invalid", CA: "missing.pem", Token: "old-token"})
	check := func(cfg, want string, args ...string) {
		t.Helper()
		out, diag, err := invokeRemoteCLI(t, cfg, append(args, "ps")...)
		if err != nil || out != "[]\n" || diag != "" || <-auth != "Bearer "+want {
			t.Fatalf("conn options: out=%q diag=%q err=%v", out, diag, err)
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
	must(t, os.Chmod(good, 0640))
	if out, diag, err := invokeRemoteCLI(t, good, "--server", address, "--ca", ca, "ps"); err == nil || !strings.Contains(err.Error(), "0600") || out != "" || strings.Contains(diag+err.Error(), "from-file") || len(auth) != 0 {
		t.Fatalf("shared config: out=%q diag=%q err=%v", out, diag, err)
	}
	t.Setenv("BASALT_SERVER", "https://configured.invalid")
	t.Setenv("BASALT_TOKEN", "remote")
	for _, args := range [][]string{{"fork", "--driver", "chosen-local-driver"}, {"merge", "--driver=chosen-local-driver"}} {
		cmd := NewRootCommand(t.TempDir())
		cmd.SetArgs(append([]string{"sandbox"}, append(args, "0123456789abcdef01234567")...))
		if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "chosen-local-driver") {
			t.Fatalf("local driver %v: %v", args, err)
		}
	}
}

func TestRemoteSandboxCommands(t *testing.T) {
	const sid, execID, second = "0123456789abcdef01234567", "123456789abcdef012345678", "23456789abcdef0123456789"
	for _, env := range []string{"BASALT_SERVER", "BASALT_TOKEN", "BASALT_CA"} {
		t.Setenv(env, "")
	}
	seenKeys := make(chan string, 3)
	large := workspace.Report{Status: "conflict", Base: "old", Revision: "new"}
	for i := range 500 {
		large.Conflicts = append(large.Conflicts, fmt.Sprintf("src/components/file-%03d.go", i))
	}
	reports := []any{workspace.Report{Status: "stale_revision", Revision: "new"}, large, map[string]string{"error": "state conflict"}}
	replies := make(chan any, len(reports))
	for _, r := range reports {
		replies <- r
	}
	address, ca := cliController(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer command-token" {
			t.Errorf("missing auth")
		}
		enc := json.NewEncoder(w)
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/sandboxclaims":
			var claim cluster.SandboxClaim
			if err := json.NewDecoder(r.Body).Decode(&claim); err != nil || claim.Template != "minimal" || claim.Workspace != "project" {
				t.Errorf("claim %+v, %v", claim, err)
			}
			seenKeys <- r.Header.Get("Idempotency-Key")
			w.WriteHeader(http.StatusAccepted)
			_ = enc.Encode(map[string]string{"id": sid})
		case "POST /v1/sandboxes/" + sid + "/fork":
			var payload struct{ Count int }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Count != 2 {
				t.Errorf("fork %+v, %v", payload, err)
			}
			seenKeys <- r.Header.Get("Idempotency-Key")
			_ = enc.Encode([]string{execID, second})
		case "GET /v1/sandboxes":
			if r.URL.Query().Get("after") == second {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, strings.Repeat("x", 10000))
				return
			}
			if r.URL.Query().Get("after") != sid {
				t.Errorf("list cursor %q", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, "[]")
		case "POST /v1/sandboxes/" + sid + "/call":
			var req rpc.Request
			_ = json.NewDecoder(r.Body).Decode(&req)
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
			_ = enc.Encode(rpc.Result{Data: b})
		case "POST /v1/sandboxes/" + sid + "/merge":
			w.WriteHeader(http.StatusConflict)
			_ = enc.Encode(<-replies)
		case "POST /v1/sandboxes/" + sid + "/preview/8080":
			_ = enc.Encode(map[string]string{"url": "https://preview.example/session"})
		case "DELETE /v1/sandboxclaims/" + sid:
			_ = enc.Encode(map[string]string{"id": sid, "state": "deleted"})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	cfg := cliConfig(t, clientConfig{Server: address, CA: ca, Token: "command-token"})
	run := func(args ...string) (string, string) {
		t.Helper()
		out, diag, err := invokeRemoteCLI(t, cfg, args...)
		must(t, err)
		return out, diag
	}
	out, diag := run("claim", "--workspace", "project", "minimal")
	key := strings.TrimPrefix(strings.TrimSpace(diag), "Idempotency-Key: ")
	if !id.Valid(key) || !strings.Contains(out, sid) {
		t.Fatalf("claim: out=%q diag=%q", out, diag)
	}
	if _, diag = run("claim", "--workspace", "project", "--idempotency-key", key, "minimal"); diag != "" {
		t.Fatalf("retry discarded key: %q", diag)
	}
	run("fork", "--count", "2", "--idempotency-key", "retry-fork", sid)
	if got := []string{<-seenKeys, <-seenKeys, <-seenKeys}; !reflect.DeepEqual(got, []string{key, key, "retry-fork"}) {
		t.Fatalf("idempotency keys %v", got)
	}
	run("ps", "--after", sid)
	out, _ = run("logs", sid)
	var page rpc.Page[rpc.LogEntry]
	if err := json.Unmarshal([]byte(out), &page); err != nil || page.Next != execID || len(page.Entries) != 1 || page.Entries[0].ID != execID {
		t.Fatalf("first log page: %s, %v", out, err)
	}
	out, _ = run("logs", "--after", page.Next, sid)
	page.Next = ""
	if err := json.Unmarshal([]byte(out), &page); err != nil || page.Next != "" || len(page.Entries) != 1 || page.Entries[0].ID != second {
		t.Fatalf("next log page: %s, %v", out, err)
	}
	if out, _ = run("logs", sid, second); strings.TrimSpace(out) != `{"stdout":"completed"}` {
		t.Fatalf("execution log: %s", out)
	}
	for _, want := range reports[:2] {
		out, _, err := invokeRemoteCLI(t, cfg, "merge", sid)
		var got workspace.Report
		if !errors.Is(err, exitStatus(2)) || json.Unmarshal([]byte(out), &got) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("merge conflict: %v %+v", err, got)
		}
	}
	out, _, err := invokeRemoteCLI(t, cfg, "merge", sid)
	var api *cluster.ControllerError
	if !errors.As(err, &api) || api.Status != http.StatusConflict || out != "" {
		t.Fatalf("lifecycle conflict: %q %v", out, err)
	}
	if _, _, err = invokeRemoteCLI(t, cfg, "ps", "--after", second); !errors.As(err, &api) || api.Status != http.StatusInternalServerError || len(api.Body) != 8192 {
		t.Fatal("controller error must remain bounded to 8 KiB")
	}
	if out, _ = run("preview", sid, "8080"); out != "https://preview.example/session\n" {
		t.Fatalf("preview URL %q", out)
	}
	if out, _ = run("release", sid); !strings.Contains(out, "deleted") {
		t.Fatalf("release %q", out)
	}
}

func TestProductCLIsInitDoctorAndLocalConsoleMux(t *testing.T) {
	// basalt-sandbox init
	sbDir := filepath.Join(t.TempDir(), "sb-proj")
	sbCmd := NewSandboxRootCommand(t.TempDir())
	var out bytes.Buffer
	sbCmd.SetOut(&out)
	sbCmd.SetErr(&out)
	sbCmd.SetArgs([]string{"init", "--template", "browser", "--dir", sbDir})
	must(t, sbCmd.Execute())
	if _, err := os.Stat(filepath.Join(sbDir, "Sandboxfile")); err != nil {
		t.Fatalf("missing Sandboxfile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sbDir, "policy.yaml")); err != nil {
		t.Fatalf("missing policy.yaml: %v", err)
	}

	// basalt-ci init & doctor
	ciOut := filepath.Join(t.TempDir(), "pipeline.yaml")
	ciCmd := NewCIRootCommand(t.TempDir())
	out.Reset()
	ciCmd.SetOut(&out)
	ciCmd.SetErr(&out)
	ciCmd.SetArgs([]string{"init", "--lang", "go", "--out", ciOut})
	must(t, ciCmd.Execute())
	if _, err := os.Stat(ciOut); err != nil {
		t.Fatalf("missing pipeline.yaml: %v", err)
	}
	ciCmd = NewCIRootCommand(t.TempDir())
	out.Reset()
	ciCmd.SetOut(&out)
	ciCmd.SetErr(&out)
	ciCmd.SetArgs([]string{"doctor"})
	must(t, ciCmd.Execute())
	if !strings.Contains(out.String(), "Basalt CI Host Doctor") {
		t.Fatalf("unexpected doctor output: %s", out.String())
	}

	// local all-in-one mux (/healthz, /v1/meta, /v1/nodes, /v1/usage, /console/)
	mux := newLocalV1Mux(nil, console.Meta{Mode: "local", Version: "0.2.0", Driver: "native", AuthRequired: false}, true)
	for _, tc := range []struct {
		path string
		code int
		want string
	}{
		{"/healthz", 200, ""},
		{"/v1/meta", 200, `"mode":"local"`},
		{"/v1/nodes", 200, `"id":"local"`},
		{"/v1/usage", 200, `"tenant":"local"`},
		{"/", 302, ""},
		{"/console/", 200, "Basalt Sandbox Console"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != tc.code || (tc.want != "" && !strings.Contains(rec.Body.String(), tc.want)) {
			t.Fatalf("%s: status=%d body=%q", tc.path, rec.Code, rec.Body.String())
		}
	}
}
