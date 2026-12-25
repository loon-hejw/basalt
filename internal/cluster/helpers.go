package cluster

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/preview"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/tracecontext"
)

const (
	controllerName = "basalt-server"
	heartbeatEvery = 5 * time.Second
	offlineAfter   = 20 * time.Second
	nodeUsageSQL   = `LATERAL (SELECT COALESCE(sum((spec->>'cpus')::numeric),0) cpu, COALESCE(sum((spec->>'memory_mib')::int),0) mem, count(*) FILTER (WHERE state IN ('starting','resuming')) starts FROM lksb_tasks WHERE node_id=n.id AND state IN ` + reserved + `) used`
)

type TLSFiles struct {
	Cert string `json:"cert"`
	Key  string `json:"key"`
	CA   string `json:"ca"`
}

type Limits struct {
	User        int `json:"per_user"`
	Tenant      int `json:"per_tenant"`
	Queue       int `json:"queue"`
	IdleSeconds int `json:"idle_seconds"`
	MaxGPUs     int `json:"max_gpus,omitempty"`
}

type ServerConfig struct {
	Preview         *preview.Config            `json:"preview,omitempty"`
	Templates       map[string]SandboxTemplate `json:"templates,omitempty"`
	WarmPools       map[string]SandboxWarmPool `json:"warm_pools,omitempty"`
	PolicyCeiling   *policy.Policy             `json:"policy_ceiling,omitempty"`
	Listen          string                     `json:"listen"`
	TLS             TLSFiles                   `json:"tls"`
	Workers         map[string]string          `json:"workers"`
	Credentials     map[string]Principal       `json:"credentials"`
	IdentityProxies []string                   `json:"identity_proxies"`
	Limits          Limits                     `json:"limits"`
}

type WorkerConfig struct {
	Drivers    []string `json:"drivers,omitempty"`
	StateRoot  string   `json:"state_root,omitempty"`
	Bundle     string   `json:"bundle,omitempty"`
	VMConfig   string   `json:"vm_config,omitempty"`
	ID         string   `json:"id"`
	Listen     string   `json:"listen"`
	Server     string   `json:"server"`
	TLS        TLSFiles `json:"tls"`
	CPUs       int      `json:"cpus"`
	Memory     int      `json:"memory_mib"`
	StartSlots int      `json:"start_slots"`
}

func ReadConfig(path string, out any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return decode(f, out)
}

func endpoint(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && u.Path == ""
}

func decode(r io.Reader, v any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

func (f TLSFiles) tlsConfig(requireAll bool) (*tls.Config, string, error) {
	cfg, serverName := &tls.Config{MinVersion: tls.VersionTLS12}, ""
	if requireAll || f.Cert != "" || f.Key != "" {
		cert, err := tls.LoadX509KeyPair(f.Cert, f.Key)
		if err != nil {
			return nil, "", err
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	if requireAll || f.CA != "" {
		pem, err := os.ReadFile(f.CA)
		if err != nil {
			return nil, "", err
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, "", errors.New("invalid cluster CA")
		}
		cfg.RootCAs, cfg.ClientCAs, serverName = roots, roots, controllerName
	}
	return cfg, serverName, nil
}

func (f TLSFiles) config() (*tls.Config, error) { cfg, _, err := f.tlsConfig(true); return cfg, err }

func client(cfg *tls.Config, name string) *http.Client {
	c := cfg.Clone()
	c.ServerName = name
	return &http.Client{
		Transport:     tracecontext.Transport{Name: "worker.rpc", Base: &http.Transport{TLSClientConfig: c, ForceAttemptHTTP2: true, DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext, TLSHandshakeTimeout: 5 * time.Second, IdleConnTimeout: 90 * time.Second}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func post(ctx context.Context, c *http.Client, address string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	cmd, isCommand := in.(command)
	if isCommand && cmd.Tool.Streaming() {
		req.Header.Set("Accept", rpc.ExecStreamType)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("node protocol HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out == nil {
		return nil
	}
	if isCommand && resp.Header.Get("Content-Type") == rpc.ExecStreamType {
		return rpc.ReadExecStream(resp.Body, cmd.Tool.Stdout, cmd.Tool.Stderr, out)
	}
	b, err := safefs.ReadLimited(resp.Body, rpc.MaxMessage)
	if err != nil {
		return err
	}
	return decode(bytes.NewReader(b), out)
}

func jsonReply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func serve(ctx context.Context, addr string, cfg *tls.Config, h http.Handler) error {
	srv := &http.Server{Addr: addr, TLSConfig: cfg, Handler: tracecontext.Handler("cluster.http", h), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, IdleTimeout: 90 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServeTLS("", "") }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stop, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if srv.Shutdown(stop) != nil {
			_ = srv.Close()
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return ctx.Err()
	}
}

func decodeBody[T any](w http.ResponseWriter, r *http.Request, limit int64, msg string) (T, error) {
	var v T
	if decode(http.MaxBytesReader(w, r.Body, limit), &v) != nil {
		return v, problem(400, msg)
	}
	return v, nil
}

func decodeOptionalBody[T any](w http.ResponseWriter, r *http.Request, limit int64, allow bool, msg string) (T, error) {
	var v T
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil || (len(bytes.TrimSpace(raw)) > 0 && (!allow || decode(bytes.NewReader(raw), &v) != nil)) {
		return v, problem(400, msg)
	}
	return v, nil
}

func requireIdempotencyKey(r *http.Request) (string, error) {
	if key := r.Header.Get("Idempotency-Key"); len(key) > 0 && len(key) <= 128 {
		return key, nil
	}
	return "", problem(400, "provide an Idempotency-Key of 1..128 bytes")
}

func (s *server) pgStore() (store, error) {
	if st, ok := s.store.(store); ok && st.db != nil {
		return st, nil
	}
	return store{}, problem(503, "cluster store unavailable")
}

func (s *server) sendCommand(ctx context.Context, cmd command) (observation, error) {
	c := s.clients[cmd.Task.Node]
	if c == nil {
		return observation{}, problem(503, "worker unavailable")
	}
	if tracecontext.Value(ctx) == "" {
		ctx = tracecontext.With(ctx, cmd.Task.traceparent)
	}
	ctx, end := tracecontext.Start(ctx, "control."+cmd.Op)
	defer end()
	var out observation
	return out, post(ctx, c, s.cfg.Workers[cmd.Task.Node]+"/internal/command", cmd, &out)
}

func (s *server) withOwnedLock(ctx context.Context, p Principal, id string, fn func(Task) error) error {
	release, ok := s.locks.Enter(ctx, id, true)
	if !ok {
		return ctx.Err()
	}
	defer release()
	t, err := s.store.owned(ctx, p, id)
	if err != nil {
		return err
	}
	return fn(t)
}

func withTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func expectOneRow(res sql.Result, err, notOne error) error {
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil {
		return e
	} else if n != 1 {
		return notOne
	}
	return nil
}

func querySlice[T any](ctx context.Context, db *sql.DB, query string, scan func(*sql.Rows) (T, error), args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s store) nodeHasCapacity(ctx context.Context, tx *sql.Tx, nodeID string, cpus float64, mem int) (bool, error) {
	var ok bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM lksb_nodes n CROSS JOIN `+nodeUsageSQL+` WHERE n.id=$1 AND n.seen>now()-$2*interval '1 second' AND used.cpu+$3 <= (n.report->>'allocatable_cpus')::int AND used.mem+$4 <= (n.report->>'allocatable_memory_mib')::int AND used.starts < (n.report->>'start_slots')::int)`,
		nodeID, offlineAfter.Seconds(), cpus, mem).Scan(&ok)
	return ok, err
}

func notFoundErr(err error, msg string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return taskProblem(missing, msg)
	}
	return err
}

type apiError struct {
	code    int
	message string
	unknown bool
}

func (e *apiError) Error() string        { return e.message }
func problem(code int, msg string) error { return &apiError{code: code, message: msg} }
func unknownOutcome(msg string) error    { return &apiError{code: 502, message: msg, unknown: true} }

func asAPIError(err error) *apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	var p *taskError
	if errors.As(err, &p) {
		return &apiError{code: map[errorKind]int{invalid: 400, missing: 404, unavailable: 409, quota: 429}[p.kind], message: p.message}
	}
	log.Printf("sandbox API: %v", err)
	return &apiError{code: 500, message: "control service error"}
}

func peer(r *http.Request, name string) bool {
	return name != "" && r.TLS != nil && len(r.TLS.VerifiedChains) > 0 && r.TLS.VerifiedChains[0][0].VerifyHostname(name) == nil
}

func (c ServerConfig) authenticate(r *http.Request) (Principal, bool) {
	for _, name := range c.IdentityProxies {
		if peer(r, name) {
			p := Principal{Tenant: r.Header.Get("X-Basalt-Tenant"), Owner: r.Header.Get("X-Basalt-Owner"), Permissions: strings.Fields(r.Header.Get("X-Basalt-Permissions"))}
			return p, p.valid()
		}
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return Principal{}, false
	}
	digest := sha256.Sum256([]byte(token))
	p, ok := c.Credentials[hex.EncodeToString(digest[:])]
	return p, ok
}

func (s *server) admitPolicy(spec *Spec, p Principal) error {
	effective, err := policy.Restrict(spec.Policy, s.cfg.PolicyCeiling)
	if err != nil {
		return err
	}
	spec.Policy = effective
	return spec.normalize(p)
}

var (
	pilotEnabled     = os.Getenv("BASALT_PILOT_METRICS") == "1"
	activeReconciles atomic.Int64
	totalReconciles  atomic.Uint64
)

func observeReconcile() func() {
	n := activeReconciles.Add(1)
	totalReconciles.Add(1)
	if pilotEnabled {
		log.Printf("pilot_reconcile_active=%d", n)
	}
	return func() { activeReconciles.Add(-1) }
}

type command struct {
	Children       []string    `json:"children,omitempty"`
	Op             string      `json:"op"`
	Task           Task        `json:"task"`
	Tool           rpc.Request `json:"tool,omitempty"`
	CheckpointID   string      `json:"checkpoint_id,omitempty"`
	CheckpointName string      `json:"checkpoint_name,omitempty"`
	ForkMode       string      `json:"fork_mode,omitempty"`
}

type observation struct {
	ResumeMode string      `json:"resume_mode,omitempty"`
	State      string      `json:"state"`
	Error      string      `json:"error,omitempty"`
	Result     *rpc.Result `json:"result,omitempty"`
	Checkpoint *Checkpoint `json:"checkpoint,omitempty"`
	DiskMS     int64       `json:"disk_ms,omitempty"`
	BootMS     int64       `json:"boot_ms,omitempty"`
}
