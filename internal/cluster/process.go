package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/rpc"
	"golang.org/x/net/websocket"
)

func (s *server) taskOffer(ctx context.Context, t Task) (Offer, error) {
	s.reportsMu.Lock()
	n, found := s.reports[t.Node]
	s.reportsMu.Unlock()
	if found && time.Since(n.seen) < offlineAfter {
		return n.report.Backends[t.Spec.backend()], nil
	}
	nodes, err := s.store.nodes(ctx)
	if err != nil {
		return Offer{}, err
	}
	for _, node := range nodes {
		if node.ID == t.Node && time.Since(node.Seen) < offlineAfter {
			return node.Backends[t.Spec.backend()], nil
		}
	}
	return Offer{}, nil
}

func (s *server) requireProcessSupport(ctx context.Context, t Task, op string) error {
	offer, err := s.taskOffer(ctx, t)
	if err != nil {
		return err
	}
	if !offer.Processes {
		return problem(409, "worker does not offer interactive processes")
	}
	if op == rpc.OpProcessStart {
		if forks, ok := s.store.(forkStore); ok {
			pending, err := forks.pendingFork(ctx, t.ID)
			if err != nil {
				return err
			}
			if pending {
				return problem(409, "sandbox is creating a disk fork")
			}
		}
	}
	// Guest templates can be upgraded independently of the worker executable.
	if op == rpc.OpProcessStart || op == rpc.OpProcessList {
		probe, err := s.rpc(ctx, t, opCall, rpc.Request{Op: rpc.OpProcessCapabilities})
		if err != nil {
			return problem(503, "process capability probe unavailable")
		}
		if probe.Error != "" || probe.Result == nil || probe.Result.Stdout != rpc.ProcessCapability {
			return problem(409, "sandbox runtime does not support interactive processes")
		}
	}
	return nil
}

func (s *server) registerProcessRoutes(handle func(string, string, authorizedHandler)) {
	const root = "/v1/sandboxes/{id}/processes"
	const process = root + "/{process_id}"
	handle("POST "+root, permissionExecute, s.processCommand(rpc.OpProcessStart))
	handle("GET "+root, permissionRead, s.processCommand(rpc.OpProcessList))
	handle("POST "+process+"/signal", permissionExecute, s.processCommand(rpc.OpProcessSignal))
	handle("POST "+process+"/resize", permissionExecute, s.processCommand(rpc.OpProcessResize))
	handle("GET "+process+"/output", permissionRead, s.processCommand(rpc.OpProcessRead))
	handle("GET "+process+"/attach", permissionExecute, s.attachProcess)
}

func outputOffset(r *http.Request) (int64, error) {
	v := r.URL.Query().Get("offset")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, problem(400, "offset must be a nonnegative byte offset")
	}
	return n, nil
}

func (s *server) processCommand(op string) authorizedHandler {
	return func(w http.ResponseWriter, r *http.Request, p Principal) error {
		req := rpc.Request{Op: op, ProcessID: r.PathValue("process_id")}
		switch op {
		case rpc.OpProcessStart:
			var spec struct {
				Args       []string `json:"args"`
				Env        []string `json:"env"`
				WorkingDir string   `json:"working_dir"`
				Timeout    int      `json:"timeout_seconds"`
				PTY        bool     `json:"pty"`
				Rows       uint16   `json:"rows"`
				Cols       uint16   `json:"cols"`
			}
			if err := decode(http.MaxBytesReader(w, r.Body, 64<<10), &spec); err != nil {
				return problem(400, "invalid process specification")
			}
			req.Args, req.Env, req.WorkingDir, req.Timeout = spec.Args, spec.Env, spec.WorkingDir, spec.Timeout
			req.PTY, req.Rows, req.Cols = spec.PTY, spec.Rows, spec.Cols
		case rpc.OpProcessSignal:
			var body struct {
				Signal string `json:"signal"`
			}
			if err := decode(http.MaxBytesReader(w, r.Body, 1024), &body); err != nil {
				return problem(400, "invalid process signal")
			}
			req.Signal = body.Signal
		case rpc.OpProcessResize:
			var body struct {
				Rows uint16 `json:"rows"`
				Cols uint16 `json:"cols"`
			}
			if err := decode(http.MaxBytesReader(w, r.Body, 1024), &body); err != nil {
				return problem(400, "invalid terminal size")
			}
			req.Rows, req.Cols = body.Rows, body.Cols
		case rpc.OpProcessRead:
			var err error
			if req.Offset, err = outputOffset(r); err != nil {
				return err
			}
		}
		result, err := s.call(r.Context(), p, r.PathValue("id"), req)
		if err != nil {
			return err
		}
		if !json.Valid(result.Data) {
			return problem(502, "worker returned an invalid process response")
		}
		status := http.StatusOK
		if op == rpc.OpProcessStart {
			status = http.StatusCreated
		}
		jsonReply(w, status, json.RawMessage(result.Data))
		return nil
	}
}

func (s *server) attachProcess(w http.ResponseWriter, r *http.Request, p Principal) error {
	offset, err := outputOffset(r)
	if err != nil {
		return err
	}
	// A non-browser client can omit Origin. A browser can attach from the controller only.
	if origin := r.Header.Get("Origin"); origin != "" {
		o, e := url.ParseRequestURI(origin)
		if e != nil || o.Scheme != "https" || o.User != nil || o.Path != "" || o.RawQuery != "" || !strings.EqualFold(o.Host, r.Host) {
			return problem(403, "invalid terminal origin")
		}
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return problem(400, "WebSocket upgrade required")
	}
	sid, pid := r.PathValue("id"), r.PathValue("process_id")
	call := func(ctx context.Context, req rpc.Request) (rpc.Result, error) {
		req.ProcessID = pid
		return s.call(ctx, p, sid, req)
	}
	// Interactive users may attach with execute permission even without read permission.
	read := func(ctx context.Context, offset int64) (rpc.ProcessPage, error) {
		var page rpc.ProcessPage
		result, err := call(ctx, rpc.Request{Op: rpc.OpProcessRead, Offset: offset})
		if err != nil {
			return page, err
		}
		if err := json.Unmarshal(result.Data, &page); err != nil {
			return page, problem(502, "worker returned invalid process output")
		}
		return page, nil
	}
	page, err := read(r.Context(), offset)
	if err != nil {
		return err
	}
	ws := websocket.Server{Handler: func(conn *websocket.Conn) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer conn.Close()
		conn.MaxPayloadBytes = 96 << 10
		inputErr := make(chan error, 1)
		go func() {
			defer cancel()
			for {
				var in struct {
					Data []byte `json:"data"`
					EOF  bool   `json:"eof"`
				}
				if err := websocket.JSON.Receive(conn, &in); err != nil {
					return
				}
				if _, err := call(ctx, rpc.Request{Op: rpc.OpProcessInput, Data: in.Data, EOF: in.EOF}); err != nil {
					inputErr <- err
					return
				}
			}
		}()
		send := func(v any) error {
			if err := conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
				return err
			}
			return websocket.JSON.Send(conn, v)
		}
		first, previouslyTruncated := true, false
		for {
			ended := page.State == "exited" && page.Next >= page.End
			if first || ended || page.Truncated && !previouslyTruncated || len(page.Frames) > 0 {
				if send(page) != nil || ended {
					return
				}
				first = false
			}
			previouslyTruncated = page.Truncated
			if page.Next >= page.End {
				select {
				case <-ctx.Done():
					select {
					case err := <-inputErr:
						_ = send(map[string]string{"error": err.Error()})
					default:
					}
					return
				case <-time.After(120 * time.Millisecond):
				}
			}
			page, err = read(ctx, page.Next)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					_ = send(map[string]string{"error": err.Error()})
				}
				return
			}
		}
	}}
	ws.ServeHTTP(w, r)
	return nil
}
