package cluster

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/console"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/metering"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/tools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func writeError(w http.ResponseWriter, err error) {
	ae := asAPIError(err)
	if ae.code == 429 || ae.code == 503 {
		w.Header().Set("Retry-After", "2")
	}
	body := map[string]any{"error": ae.message}
	if ae.unknown {
		body["outcome_unknown"] = true
	}
	jsonReply(w, ae.code, body)
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	s.registerRoutes(mux)
	return s.previewHosts(mux)
}

type routeMux interface {
	HandleFunc(string, func(http.ResponseWriter, *http.Request))
}

func (s *server) registerRoutes(mux routeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if s.health != nil && s.health(ctx) != nil {
			http.Error(w, "database unavailable", 503)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /metrics", s.authorize(permissionNodes, func(w http.ResponseWriter, r *http.Request, p Principal) error {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		if _, err := fmt.Fprintf(w, "# TYPE basalt_reconciles_active gauge\nbasalt_reconciles_active %d\n# TYPE basalt_reconciles_total counter\nbasalt_reconciles_total %d\n", activeReconciles.Load(), totalReconciles.Load()); err != nil {
			panic(http.ErrAbortHandler)
		}
		return nil
	}))
	mux.HandleFunc("POST /internal/nodes/{id}", s.heartbeat)
	handle := func(pattern, perm string, handler authorizedHandler) { mux.HandleFunc(pattern, s.authorize(perm, handler)) }
	for _, r := range []struct {
		pattern, perm string
		h             authorizedHandler
	}{
		{"POST /v1/sandboxes/{id}/pause", permissionManage, s.memoryAction(opPause)},
		{"POST /v1/sandboxes/{id}/resume", permissionManage, s.memoryAction(opResume)},
		{"POST /v1/sandboxes/{id}/checkpoints", permissionManage, s.createCheckpoint},
		{"GET /v1/sandboxes/{id}/checkpoints", permissionRead, s.listCheckpoints},
		{"POST /v1/checkpoints/{id}/publish", permissionManage, s.publishCheckpoint},
		{"POST /v1/checkpoints/{id}/clone", permissionManage, s.cloneCheckpoint},
		{"GET /v1/rollouts/{id}", permissionRead, s.getRollout},
		{"POST /v1/rollouts/{id}/exec", permissionExecute, s.execRollout},
		{"DELETE /v1/rollouts/{id}", permissionManage, s.deleteRollout},
		{"POST /v1/sandboxes/{id}/rewind", permissionManage, s.rewindSandbox},
		{"POST /v1/sandboxes/{id}/install", permissionManage, s.installPackages},
		{"POST /v1/sandboxes/{id}/fork", permissionManage, s.forkSandbox},
		{"POST /v1/sandboxes/{id}/merge", permissionManage, s.mergeSandbox},
		{"POST /v1/sandboxes", permissionManage, s.submit},
		{"POST /v1/sandboxclaims", permissionManage, s.submitClaim},
		{"DELETE /v1/sandboxclaims/{id}", permissionManage, s.releaseClaim},
		{"GET /v1/sandboxes", permissionRead, s.listSandboxes},
		{"GET /v1/sandboxes/{id}", permissionRead, s.getSandbox},
		{"POST /v1/sandboxes/{id}/start", permissionManage, s.lifecycle(opStart)},
		{"POST /v1/sandboxes/{id}/stop", permissionManage, s.lifecycle(opStop)},
		{"DELETE /v1/sandboxes/{id}", permissionManage, s.lifecycle("delete")},
		{"POST /v1/sandboxes/{id}/call", "", s.callTool},
		{"POST /v1/sandboxes/{id}/mcp", "", s.serveMCP},
		{"DELETE /v1/sandboxes/{id}/mcp", "", s.serveMCP},
		{"GET /v1/usage", permissionRead, s.usage},
		{"GET /v1/nodes", permissionNodes, s.listNodes},
		{"GET /v1/browser-profiles", permissionRead, s.listBrowserProfiles},
		{"DELETE /v1/browser-profiles/{id}", permissionManage, s.deleteBrowserProfile},
	} {
		handle(r.pattern, r.perm, r.h)
	}
	for _, method := range []string{"GET", "PUT", "POST", "OPTIONS"} {
		handle(method+" /v1/sandboxes/{id}/stage", permissionExecute, s.stage)
	}
	s.registerProcessRoutes(handle)
	s.registerPreviewRoutes(mux)
	console.Register(mux, console.Meta{
		Mode:         "cluster",
		Version:      "0.2.0",
		AuthRequired: true,
		Capabilities: []string{"sandboxes", "checkpoints", "fork", "rollouts", "preview", "mcp", "usage"},
	}, true)
}

func (s *server) availability(ctx context.Context, t *Task) error {
	switch t.State {
	case forkState, bindingState, taskstate.Starting, taskstate.Pausing, taskstate.Resuming, taskstate.Running, taskstate.Executing, taskstate.Stopping, taskstate.Removing, taskstate.Recovery:
		ok, err := s.store.online(ctx, t.Node)
		if err != nil {
			return err
		}
		if !ok || s.clients[t.Node] == nil {
			t.State, t.Failure = taskstate.Unknown, "worker unavailable; awaiting reconciliation"
		}
	}
	return nil
}

func (s *server) show(w http.ResponseWriter, ctx context.Context, status int, t Task) error {
	if err := s.availability(ctx, &t); err != nil {
		return err
	}
	jsonReply(w, status, t)
	return nil
}

func (s *server) call(ctx context.Context, p Principal, id string, req rpc.Request) (rpc.Result, error) {
	var empty rpc.Result
	if req.Op == rpc.OpInstall {
		if err := rpc.ValidatePackages(req.Args); err != nil {
			return empty, problem(400, err.Error())
		}
	} else if err := req.ValidateTool(); err != nil {
		return empty, problem(400, err.Error())
	}
	perm := permissionExecute
	if req.ReadOnly() && !(req.Op == rpc.OpProcessRead && p.allows(permissionExecute)) {
		perm = permissionRead
	}
	if req.Op == rpc.OpInstall {
		perm = permissionManage
	}
	if !p.allows(perm) {
		return empty, problem(403, "permission required: "+perm)
	}
	if _, err := s.store.owned(ctx, p, id); err != nil {
		return empty, err
	}
	enter := s.locks.Enter
	if req.ReadOnly() || req.Op == rpc.OpExec {
		enter = s.locks.Shared
	}
	release, ok := enter(ctx, id, true)
	if !ok {
		return empty, ctx.Err()
	}
	defer release()
	if req.Op == rpc.OpExec {
		done, ok := s.locks.Enter(ctx, "exec/"+id, true)
		if !ok {
			return empty, ctx.Err()
		}
		defer done()
	}
	t, err := s.store.owned(ctx, p, id)
	if err != nil {
		return empty, err
	}
	if err = s.availability(ctx, &t); err != nil {
		return empty, err
	}
	if t.State == taskstate.Unknown {
		return empty, problem(503, "worker unavailable")
	}
	if t.State != taskstate.Running || t.Spec.Kind != "session" || t.Deleting {
		return empty, conflict(t.State)
	}
	if rpc.IsProcessOp(req.Op) {
		if err := s.requireProcessSupport(ctx, t, req.Op); err != nil {
			return empty, err
		}
	}
	if req.Op == rpc.OpExec || req.Op == rpc.OpProcessStart {
		if err := p.cachePermission(t.Spec); err != nil {
			return empty, err
		}
	}
	if req.Op == rpc.OpInstall && !t.Spec.AllowPackageInstall {
		return empty, problem(403, "package installation is disabled")
	}
	if req.IsWorkspace() && t.Spec.Workspace == "" {
		return empty, problem(400, "sandbox has no project workspace")
	}
	if err = s.store.touch(ctx, id, false); err != nil {
		return empty, err
	}
	out, err := s.rpc(ctx, t, opCall, req)
	if err != nil {
		if rpc.IsProcessOp(req.Op) && req.ReadOnly() {
			return empty, problem(http.StatusBadGateway, "worker process response unavailable")
		}
		return empty, unknownOutcome("worker reply unavailable; tool outcome unknown, request was not replayed")
	}
	if out.Error != "" || out.Result == nil {
		if out.Error == rpc.ErrActiveProcesses.Error() {
			return empty, problem(http.StatusConflict, out.Error)
		}
		if rpc.IsProcessOp(req.Op) {
			switch out.Error {
			case rpc.ErrProcessNotFound.Error():
				return empty, problem(404, out.Error)
			case rpc.ErrProcessCapacity.Error():
				return empty, problem(429, out.Error)
			}
			return empty, problem(409, out.Error)
		}
		if (req.Op == rpc.OpInstall || req.Op == rpc.OpExec) && out.State == taskstate.Running {
			return empty, unknownOutcome("command outcome unknown; request was not replayed: " + out.Error)
		}
		return empty, problem(502, "sandbox tool: "+out.Error)
	}
	if err = s.store.touch(ctx, id, req.Op == rpc.OpExec && out.Result.ExitCode == 0 && !out.Result.TimedOut); err != nil {
		return empty, unknownOutcome("result accounting failed; request was not replayed")
	}
	return *out.Result, nil
}

func (s *server) heartbeat(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.cfg.Workers[id]; !ok || !peer(r, id) {
		http.Error(w, "registered worker certificate required", 403)
		return
	}
	rep, err := decodeBody[Report](w, r, 1<<20, "invalid worker report")
	if err != nil || !rep.valid() {
		http.Error(w, "invalid worker report", 400)
		return
	}
	if err := s.store.heartbeat(r.Context(), id, rep); err != nil {
		writeError(w, err)
		return
	}
	if s.reportChanged(id, rep) {
		s.notify()
	}
	jsonReply(w, 200, struct{}{})
}

func (s *server) submit(w http.ResponseWriter, r *http.Request, p Principal) error {
	key, err := requireIdempotencyKey(r)
	if err != nil {
		return err
	}
	spec, err := decodeBody[Spec](w, r, 64<<10, "invalid sandbox specification")
	if err != nil {
		return err
	}
	if err := s.admitPolicy(&spec, p); err != nil {
		return problem(400, err.Error())
	}
	if err := p.cachePermission(spec); err != nil {
		return err
	}
	if spec.Kind != "session" && !p.allows(permissionExecute) {
		return problem(403, "execute permission required for jobs")
	}
	t, err := s.store.submit(r.Context(), p, key, spec)
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/v1/sandboxes/"+t.ID)
	return s.show(w, r.Context(), 202, t)
}

func (s *server) listSandboxes(w http.ResponseWriter, r *http.Request, p Principal) error {
	after := r.URL.Query().Get("after")
	if after != "" && !taskid.Valid(after) {
		return problem(400, "invalid pagination cursor")
	}
	rows, err := s.store.list(r.Context(), p, after)
	if err != nil {
		return err
	}
	for i := range rows {
		if err := s.availability(r.Context(), &rows[i]); err != nil {
			return err
		}
	}
	jsonReply(w, 200, rows)
	return nil
}

func (s *server) getSandbox(w http.ResponseWriter, r *http.Request, p Principal) error {
	t, err := s.store.owned(r.Context(), p, r.PathValue("id"))
	if err != nil {
		return err
	}
	return s.show(w, r.Context(), 200, t)
}

func (s *server) installPackages(w http.ResponseWriter, r *http.Request, p Principal) error {
	body, err := decodeBody[struct {
		Packages []string `json:"packages"`
	}](w, r, 16<<10, "invalid package list")
	if err != nil {
		return err
	}
	out, err := s.call(r.Context(), p, r.PathValue("id"), rpc.Request{Op: rpc.OpInstall, Args: body.Packages})
	if err != nil {
		return err
	}
	jsonReply(w, 200, out)
	return nil
}

func (s *server) callTool(w http.ResponseWriter, r *http.Request, p Principal) error {
	req, err := decodeBody[rpc.Request](w, r, rpc.MaxMessage, "invalid tool request")
	if err != nil {
		return err
	}
	if req.Op == rpc.OpInstall {
		return problem(400, "use the package management endpoint")
	}
	if req.Op == rpc.OpExec && r.Header.Get("Accept") == rpc.ExecStreamType {
		return rpc.StreamTool(r.Context(), w, func(ctx context.Context, stdout, stderr io.Writer) (rpc.Result, error) {
			req.Stdout, req.Stderr = stdout, stderr
			return s.call(ctx, p, r.PathValue("id"), req)
		})
	}
	out, err := s.call(r.Context(), p, r.PathValue("id"), req)
	if err != nil {
		return err
	}
	jsonReply(w, 200, out)
	return nil
}

func (s *server) serveMCP(w http.ResponseWriter, r *http.Request, p Principal) error {
	if !p.allows(permissionRead) && !p.allows(permissionExecute) {
		return problem(403, "tool permission required")
	}
	t, err := s.store.owned(r.Context(), p, r.PathValue("id"))
	if err != nil {
		return err
	}
	if t.Spec.Kind != "session" || t.State == taskstate.Deleted {
		return conflict(t.State)
	}
	stream, err := tools.ProgressRequest(w, r)
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return problem(413, "MCP request exceeds message limit")
		}
		if r.Context().Err() != nil {
			return r.Context().Err()
		}
		return problem(400, "could not read MCP request")
	}
	mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		call := func(ctx context.Context, req rpc.Request) (rpc.Result, error) { return s.call(ctx, p, t.ID, req) }
		srv := tools.Server(call, t.Spec.Workspace != "", t.ID)
		if s.requireProcessSupport(r.Context(), t, rpc.OpProcessList) == nil {
			tools.AddProcessTools(srv, call)
		}
		return srv
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: !stream, MaxRequestBodyBytes: rpc.MaxMessage}).ServeHTTP(w, r)
	return nil
}

func (s *server) listNodes(w http.ResponseWriter, r *http.Request, _ Principal) error {
	out, err := s.store.nodes(r.Context())
	if err != nil {
		return err
	}
	jsonReply(w, 200, out)
	return nil
}

func (s *server) lifecycle(op string) authorizedHandler {
	return func(w http.ResponseWriter, r *http.Request, p Principal) error {
		id := r.PathValue("id")
		t, err := s.store.owned(r.Context(), p, id)
		if err != nil {
			return err
		}
		if op == "delete" && t.State == bindingState && s.pools != nil {
			t, err = scanTask(s.pools.store.db.QueryRowContext(r.Context(),
				"UPDATE lksb_tasks SET deleting=true WHERE id=$1 AND tenant=$2 AND owner=$3 AND state='binding' RETURNING "+columns, id, p.Tenant, p.Owner))
			if err == nil {
				if cancel, ok := s.bindCancels.Load(id); ok {
					cancel.(context.CancelFunc)()
				}
				return s.show(w, r.Context(), http.StatusAccepted, t)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		release, ok := s.locks.Enter(r.Context(), id, true)
		if !ok {
			return r.Context().Err()
		}
		defer release()
		if err := s.store.action(r.Context(), p, id, op); err != nil {
			return err
		}
		if t, err = s.store.owned(r.Context(), p, id); err != nil {
			return err
		}
		return s.show(w, r.Context(), 202, t)
	}
}

func (s *server) stage(w http.ResponseWriter, r *http.Request, p Principal) error {
	if r.Method != http.MethodGet && r.Method != http.MethodPut && r.Method != http.MethodPost && r.Method != http.MethodOptions {
		return problem(405, "expected GET, PUT or POST")
	}
	ctx, id := r.Context(), r.PathValue("id")
	if _, err := s.store.owned(ctx, p, id); err != nil {
		return err
	}
	return s.withOwnedLock(ctx, p, id, func(t Task) error {
		if t.Spec.Kind != "stage" || t.Spec.Workspace != "" || t.Deleting || t.State != taskstate.Running {
			return conflict(t.State)
		}
		if err := safefs.WorkspaceTarget(t.Spec.WorkingDir); err != nil {
			return problem(400, err.Error())
		}
		if err := s.availability(ctx, &t); err != nil {
			return err
		}
		if t.State == taskstate.Unknown {
			return problem(503, "worker unavailable")
		}
		r.Header.Set(rpc.StageScopeHeader, fmt.Sprintf("%x", sha256.Sum256([]byte(t.Tenant+"\x00"+t.Owner+"\x00"+t.Spec.Workspace))))
		if r.Header.Get(rpc.StageSyncHeader) != "" && r.Method != http.MethodOptions && r.Method != http.MethodPut {
			return problem(400, "invalid stage sync method")
		}
		limit := int64(t.Spec.Disk) << 30
		if r.Method == http.MethodOptions || r.Method == http.MethodPut {
			if r.Method == http.MethodPut {
				if r.ContentLength > limit {
					return problem(413, "workspace exceeds disk allowance")
				}
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			r.Header.Set(rpc.StageLimitHeader, strconv.FormatInt(limit, 10))
		}
		if r.Method == http.MethodPost {
			if err := p.cachePermission(t.Spec); err != nil {
				return err
			}
			cmd, err := rpc.ReadStageCommand(w, r)
			if err != nil || !slices.Equal(cmd.Args, t.Spec.Args) || cmd.Timeout != t.Spec.Timeout || cmd.WorkingDir != t.Spec.WorkingDir {
				return problem(400, "command differs from the admitted pipeline stage")
			}
			body, contentType, err := cmd.RequestBody()
			if err != nil {
				return err
			}
			r.Body = struct {
				io.Reader
				io.Closer
			}{body, r.Body}
			r.Header.Set("Content-Type", contentType)
			if err = s.store.claimStage(ctx, id); err != nil {
				return err
			}
		} else if err := s.store.touch(ctx, id, false); err != nil {
			return err
		}
		defer func() {
			finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := s.store.touch(finish, id, false); err != nil {
				log.Printf("stage %s: update last activity: %v", id, err)
			}
		}()
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
		(rpc.StageClient{HTTP: s.clients[t.Node], URL: s.cfg.Workers[t.Node] + "/internal/stage/" + t.Spec.backend() + "/" + t.ID}).Forward(w, r)
		return nil
	})
}

func (s *server) usage(w http.ResponseWriter, r *http.Request, p Principal) error {
	q := r.URL.Query()
	if tenant := q.Get("tenant"); tenant != "" && tenant != p.Tenant {
		return problem(403, "tenant not authorized")
	}
	after := q.Get("after")
	if after != "" && !taskid.Valid(after) {
		return problem(400, "invalid usage cursor")
	}
	limit := 100
	var err error
	if q.Has("limit") {
		if limit, err = strconv.Atoi(q.Get("limit")); err != nil || limit < 1 || limit > 1000 {
			return problem(400, "limit must be between 1 and 1000")
		}
	}
	until := time.Now().UTC()
	if q.Has("until") {
		if until, err = time.Parse(time.RFC3339Nano, q.Get("until")); err != nil || until.After(time.Now()) {
			return problem(400, "until must be an RFC3339 timestamp in the past")
		}
	}
	from := until.Add(-24 * time.Hour)
	if q.Has("from") {
		if from, err = time.Parse(time.RFC3339Nano, q.Get("from")); err != nil || !from.Before(until) {
			return problem(400, "from must precede until")
		}
	}
	st, err := s.pgStore()
	if err != nil {
		return err
	}
	rows, err := metering.Query(r.Context(), st.db, p.Tenant, p.Owner, after, from, until, limit+1)
	if err != nil {
		return err
	}
	next := ""
	if len(rows) > limit {
		rows, next = rows[:limit], rows[limit-1].Sandbox
		w.Header().Set("X-Basalt-Next", next)
	}
	if r.Header.Get("Accept") == "application/x-ndjson" {
		w.Header().Set("Content-Type", "application/x-ndjson")
		enc := json.NewEncoder(w)
		for _, row := range rows {
			if enc.Encode(row) != nil {
				panic(http.ErrAbortHandler)
			}
		}
		return nil
	}
	jsonReply(w, 200, map[string]any{"tenant": p.Tenant, "owner": p.Owner, "from": from, "until": until, "items": rows, "next": next})
	return nil
}

type authorizedHandler func(http.ResponseWriter, *http.Request, Principal) error

func (s *server) authorize(perm string, f authorizedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.cfg.authenticate(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, problem(401, "verified identity required"))
			return
		}
		if perm != "" && !p.allows(perm) {
			writeError(w, problem(403, "permission required: "+perm))
			return
		}
		if id := r.PathValue("id"); id != "" && !taskid.Valid(id) {
			writeError(w, problem(404, "sandbox not found"))
			return
		}
		err := f(w, r, p)
		if r.Method != http.MethodGet && r.Method != http.MethodOptions {
			slog.InfoContext(r.Context(), "sandbox request", "operation", r.Pattern, "tenant", p.Tenant, "owner", p.Owner, "sandbox", r.PathValue("id"), "ok", err == nil)
			if err == nil && (perm == permissionManage || strings.HasSuffix(r.Pattern, "/fork")) {
				s.notify()
			}
		}
		if err != nil {
			writeError(w, err)
		}
	}
}
