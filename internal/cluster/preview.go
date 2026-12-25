package cluster

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/preview"
)

const previewLogin = "/_basalt/preview/login"
const previewExchange = "/.basalt/exchange"

var loginForm = template.Must(template.New("login").Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><title>Open basalt preview</title><h1>Open sandbox preview</h1><p>Sandbox {{.ID}}, port {{.Port}}</p><form method="post"><label>Controller bearer token <input type="password" name="token" required autocomplete="off"></label><button>Open preview</button></form></html>`))

func (s *server) registerPreviewRoutes(mux routeMux) {
	mux.HandleFunc("POST /v1/sandboxes/{id}/preview/{port}", s.authorize(permissionExecute, s.issuePreview))
	mux.HandleFunc("GET /v1/sandboxes/{id}/preview/{port}/{path...}", s.previewEntry)
	mux.HandleFunc("GET "+previewLogin, s.loginPreview)
	mux.HandleFunc("POST "+previewLogin, s.loginPreview)
}

func (s *server) previewHosts(next http.Handler) http.Handler {
	if s.preview == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, port, zone := s.preview.Target(r.Host)
		if !zone {
			next.ServeHTTP(w, r)
			return
		}
		if key == "" || r.TLS == nil {
			http.Error(w, "unknown preview host", http.StatusMisdirectedRequest)
			return
		}
		s.servePreviewHost(w, r, key, port)
	})
}

func (s *server) previewAccess(ctx context.Context, p Principal, key string, port int) (Task, error) {
	if !p.allows(permissionExecute) || !id.Valid(key) || !policy.ValidPreviewPort(port) {
		return Task{}, problem(403, "preview target denied")
	}
	t, err := s.store.owned(ctx, p, key)
	if err != nil {
		var miss *taskError
		if errors.As(err, &miss) && miss.kind == missing {
			return Task{}, problem(403, "preview target denied")
		}
		return Task{}, err
	}
	if !t.Spec.Policy.PermitsPreview(port) {
		return Task{}, problem(403, "preview port is disabled")
	}
	if t.Deleting || t.State != taskstate.Running || t.Ready == nil || t.Spec.Kind != "session" {
		return Task{}, problem(409, "preview session is not running")
	}
	offer, err := s.taskOffer(ctx, t)
	if err != nil {
		return Task{}, err
	}
	if !offer.Preview {
		return Task{}, problem(409, "worker does not offer preview")
	}
	if s.clients[t.Node] == nil {
		return Task{}, problem(503, "worker unavailable")
	}
	return t, nil
}

func (s *server) issuePreview(w http.ResponseWriter, r *http.Request, p Principal) error {
	if s.preview == nil {
		return problem(404, "preview is disabled")
	}
	if !s.preview.Allow(p.Tenant, p.Owner) {
		return problem(429, "preview request rate exceeded")
	}
	key := r.PathValue("id")
	port, _ := strconv.Atoi(r.PathValue("port"))
	t, err := s.previewAccess(r.Context(), p, key, port)
	if err != nil {
		return err
	}
	if err = s.probePreview(r.Context(), t, port); err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	reply := map[string]string{"url": s.preview.Control.String() + "/v1/sandboxes/" + key + "/preview/" + strconv.Itoa(port) + "/"}
	if port == 9222 {
		host := s.preview.Host(key, port)
		reply["cdp_http_url"], reply["cdp_ws_url"] = "https://"+host, "wss://"+host
	}
	jsonReply(w, http.StatusOK, reply)
	return nil
}

func (s *server) previewWorkerURL(t Task, port int) *url.URL {
	dst, _ := url.Parse(s.cfg.Workers[t.Node])
	dst.Path = "/internal/preview/" + t.Spec.backend() + "/" + t.ID + "/" + strconv.Itoa(port)
	return dst
}

func (s *server) probePreview(ctx context.Context, t Task, port int) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, s.previewWorkerURL(t, port).String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set(preview.ProbeHeader, "1")
	req.Header.Set(preview.TenantHeader, t.Tenant)
	req.Header.Set(preview.OwnerHeader, t.Owner)
	resp, err := s.clients[t.Node].Do(req)
	if err != nil {
		return problem(503, "preview worker unavailable")
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNoContent && resp.Header.Get(preview.ProbeHeader) == "1":
		return nil
	case resp.StatusCode == http.StatusForbidden:
		return problem(403, "preview target denied")
	case resp.StatusCode >= 500:
		return problem(503, "preview runtime unavailable")
	default:
		return problem(409, "sandbox runtime does not support preview")
	}
}

func securePreviewPage(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
}

func (s *server) controlPreviewHost(w http.ResponseWriter, r *http.Request) bool {
	if s.preview == nil {
		http.NotFound(w, r)
		return false
	}
	if r.TLS == nil || !strings.EqualFold(s.preview.Control.Host, r.Host) {
		http.Error(w, "wrong preview control host", http.StatusMisdirectedRequest)
		return false
	}
	securePreviewPage(w)
	return true
}

func safePreviewNext(raw string) (*url.URL, error) {
	u, err := url.ParseRequestURI(cmp.Or(raw, "/"))
	if err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") || strings.ContainsAny(u.Path, "\\\r\n") || strings.HasPrefix(u.Path, "/.basalt/") {
		return nil, errors.New("invalid preview application path")
	}
	return u, nil
}

func (s *server) previewEntry(w http.ResponseWriter, r *http.Request) {
	if !s.controlPreviewHost(w, r) {
		return
	}
	key := r.PathValue("id")
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || !id.Valid(key) || !policy.ValidPreviewPort(port) {
		http.Error(w, "invalid preview target", 403)
		return
	}
	if p, ok := s.cfg.authenticate(r); ok {
		if _, err = s.previewAccess(r.Context(), p, key, port); err != nil {
			writeError(w, err)
			return
		}
	} else if r.Header.Get("Authorization") != "" {
		http.Error(w, "invalid controller credential", 401)
		return
	}
	prefix := "/v1/sandboxes/" + key + "/preview/" + r.PathValue("port")
	if !strings.HasPrefix(r.URL.EscapedPath(), prefix+"/") {
		http.Error(w, "invalid preview path", 400)
		return
	}
	target, err := safePreviewNext(strings.TrimPrefix(r.URL.EscapedPath(), prefix))
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	target.Scheme, target.Host, target.RawQuery = "https", s.preview.Host(key, port), r.URL.RawQuery
	http.Redirect(w, r, target.String(), http.StatusSeeOther)
}

func (s *server) loginPreview(out http.ResponseWriter, r *http.Request) {
	w := &previewResponse{out, http.StatusOK}
	if !s.controlPreviewHost(w, r) {
		return
	}
	q := r.URL.Query()
	key, challenge := q.Get("id"), q.Get("challenge")
	port, err := strconv.Atoi(q.Get("port"))
	next, e := safePreviewNext(q.Get("next"))
	if err != nil || e != nil || !id.Valid(key) || !policy.ValidPreviewPort(port) || len(challenge) != 43 {
		http.Error(w, "invalid preview login", http.StatusBadRequest)
		return
	}
	var p Principal
	defer func() {
		slog.InfoContext(r.Context(), "preview login", "sandbox", key, "port", port, "tenant", p.Tenant, "owner", p.Owner, "status", w.status)
	}()
	if r.Method == http.MethodPost {
		if !strings.EqualFold(r.Header.Get("Origin"), s.preview.Control.String()) {
			http.Error(w, "invalid login origin", 403)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8192)
		if err = r.ParseForm(); err != nil {
			http.Error(w, "invalid login form", 400)
			return
		}
		if tok := r.PostForm.Get("token"); tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	p, ok := s.cfg.authenticate(r)
	if !ok {
		if r.Method == http.MethodPost || r.Header.Get("Authorization") != "" {
			http.Error(w, "controller credential required", 401)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; form-action 'self' https://"+s.preview.Host(key, port)+"; frame-ancestors 'none'; base-uri 'none'")
		_ = loginForm.Execute(w, struct {
			ID   string
			Port int
		}{key, port})
		return
	}
	if !s.preview.Allow(p.Tenant, p.Owner) {
		writeError(w, problem(429, "preview request rate exceeded"))
		return
	}
	t, err := s.previewAccess(r.Context(), p, key, port)
	if err != nil {
		writeError(w, err)
		return
	}
	if err = s.probePreview(r.Context(), t, port); err != nil {
		writeError(w, err)
		return
	}
	grant := preview.Claims{Kind: "ticket", Tenant: p.Tenant, Owner: p.Owner, ID: key, Port: port, Ready: t.Ready.UnixMicro(), Expires: time.Now().Add(time.Minute).Unix(), Challenge: challenge}
	q = url.Values{"ticket": {s.preview.Sign(grant)}, "next": {next.RequestURI()}}
	to := url.URL{Scheme: "https", Host: s.preview.Host(key, port), Path: previewExchange, RawQuery: q.Encode()}
	http.Redirect(w, r, to.String(), http.StatusSeeOther)
}

type previewResponse struct {
	http.ResponseWriter
	status int
}

func (w *previewResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *previewResponse) WriteHeader(status int) {
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (s *server) servePreviewHost(out http.ResponseWriter, r *http.Request, key string, port int) {
	w := &previewResponse{out, http.StatusOK}
	var subject Principal
	defer func() {
		slog.InfoContext(r.Context(), "preview access", "tenant", subject.Tenant, "owner", subject.Owner, "sandbox", key, "port", port, "method", r.Method, "status", w.status)
	}()
	securePreviewPage(w)
	exchange := r.URL.Path == previewExchange
	if strings.HasPrefix(r.URL.Path, "/.basalt/") && !exchange {
		http.NotFound(w, r)
		return
	}
	var grant preview.Claims
	var valid, bearerAuth bool
	var bearerPrincipal Principal
	if exchange {
		if r.Method != http.MethodGet {
			http.Error(w, "GET required", 405)
			return
		}
		grant, valid = s.preview.Check(r.URL.Query().Get("ticket"), "ticket", key, port)
		nonce, e := r.Cookie(preview.CookiePrefix + "Nonce")
		if e != nil || !valid || subtle.ConstantTimeCompare([]byte(preview.Challenge(nonce.Value)), []byte(grant.Challenge)) != 1 {
			http.Error(w, "invalid or expired preview ticket", 403)
			return
		}
	} else if c, e := r.Cookie(preview.CookiePrefix + "Session"); e == nil {
		if grant, valid = s.preview.Check(c.Value, "session", key, port); !valid {
			preview.Cookie(w, "Session", "", -1)
			http.Error(w, "preview session expired", 403)
			return
		}
	} else if r.Header.Get("Authorization") != "" {
		if bp, ok := s.cfg.authenticate(r); ok {
			bearerAuth, bearerPrincipal, valid = true, bp, true
		} else {
			http.Error(w, "invalid controller credential", 401)
			return
		}
	}
	if !valid {
		if r.Method != http.MethodGet || !strings.Contains(r.Header.Get("Accept"), "text/html") {
			http.Error(w, "preview authentication required", 401)
			return
		}
		next, err := safePreviewNext(r.URL.RequestURI())
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		nonce := preview.Nonce()
		preview.Cookie(w, "Nonce", nonce, 120)
		q := url.Values{"id": {key}, "port": {strconv.Itoa(port)}, "challenge": {preview.Challenge(nonce)}, "next": {next.RequestURI()}}
		http.Redirect(w, r, s.preview.Control.String()+previewLogin+"?"+q.Encode(), http.StatusSeeOther)
		return
	}
	p := Principal{Tenant: grant.Tenant, Owner: grant.Owner, Permissions: []string{permissionExecute}}
	if bearerAuth {
		p = bearerPrincipal
	}
	subject = p
	if !s.preview.Allow(p.Tenant, p.Owner) {
		writeError(w, problem(429, "preview request rate exceeded"))
		return
	}
	t, err := s.previewAccess(r.Context(), p, key, port)
	if err != nil {
		writeError(w, err)
		return
	}
	if !bearerAuth && t.Ready.UnixMicro() != grant.Ready {
		http.Error(w, "preview belongs to a previous sandbox run", 403)
		return
	}
	if exchange {
		next, e := safePreviewNext(r.URL.Query().Get("next"))
		if e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		grant.Kind, grant.Expires, grant.Challenge = "session", time.Now().Add(10*time.Minute).Unix(), ""
		preview.Cookie(w, "Nonce", "", -1)
		preview.Cookie(w, "Session", s.preview.Sign(grant), 600)
		next.Scheme, next.Host = "https", s.preview.Host(key, port)
		http.Redirect(w, r, next.String(), http.StatusSeeOther)
		return
	}
	origin := r.Header.Get("Origin")
	if !bearerAuth && (origin != "" || (r.Method != http.MethodGet && r.Method != http.MethodHead) || r.Header.Get("Upgrade") != "") && origin != "https://"+s.preview.Host(key, port) {
		http.Error(w, "invalid application origin", 403)
		return
	}
	if r.Header.Get("Service-Worker") == "script" || r.Header.Get("Sec-Fetch-Dest") == "serviceworker" {
		http.Error(w, "service workers cannot outlive preview authorization", http.StatusForbidden)
		return
	}
	if err = s.store.touch(r.Context(), t.ID, false); err != nil {
		writeError(w, err)
		return
	}
	dst := s.previewWorkerURL(t, port)
	w.Header().Del("Content-Security-Policy")
	w.Header().Del("Referrer-Policy")
	ctx := r.Context()
	if !bearerAuth {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Unix(grant.Expires, 0))
		defer cancel()
	}
	var opts preview.ForwardOptions
	if port == 9222 {
		opts = preview.ForwardOptions{RewriteCDP: true, PublicHost: s.preview.Host(key, port), PublicScheme: "https"}
	}
	preview.ForwardWithOptions(w, r.WithContext(ctx), s.clients[t.Node].Transport, *dst, r.URL.EscapedPath(), p.Tenant, p.Owner, false, opts)
}
