// Package rpc is the bounded RPC shared by the host and the guest.
package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hejw/basalt/internal/tracecontext"
	"io"
	"io/fs"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/workspace"
)

const (
	OpExec            = "exec"
	OpRead            = "read"
	OpWrite           = "write"
	OpHealth          = "health"
	OpShutdown        = "shutdown"
	OpQuiesce         = "quiesce"
	OpPostRestore     = "post_restore"
	OpSnapshotSupport = "memory_snapshot_support"
	Sealed            = "sealed"
	OpStop            = "stop"
	// These wire values and the streaming path are shared with earlier guest templates.
	OpWorkspaceEnabled = "project_enabled"
	OpWorkspacePrepare = "project_prepare"
	WorkspaceFilesPath = "/project-files"
	WorkspaceSave      = "workspace_save"
	WorkspaceSync      = "workspace_sync"

	Workspace = "/workspace"
	AgentPort = 7000
	ProxyPort = 7001

	MaxFile    = safefs.MaxFile
	MaxOutput  = process.MaxOutput
	MaxMessage = 12 << 20
	MaxTimeout = 600
)

var ErrUnknownTool = errors.New("unknown tool")

type Request struct {
	// Output sinks are attached by the transport at each hop of a streaming exec.
	Stdout     io.Writer `json:"-"`
	Stderr     io.Writer `json:"-"`
	Env        []string  `json:"env,omitempty"`
	WorkingDir string    `json:"working_dir,omitempty"`
	Op         string    `json:"op"`
	ProcessID  string    `json:"process_id,omitempty"`
	PTY        bool      `json:"pty,omitempty"`
	Rows       uint16    `json:"rows,omitempty"`
	Cols       uint16    `json:"cols,omitempty"`
	Offset     int64     `json:"offset,omitempty"`
	Signal     string    `json:"signal,omitempty"`
	EOF        bool      `json:"eof,omitempty"`
	Args       []string  `json:"args,omitempty"`
	Path       string    `json:"path,omitempty"`
	Cursor     string    `json:"cursor,omitempty"`
	TreeDeny   []string  `json:"tree_deny,omitempty"`
	Data       []byte    `json:"data,omitempty"`
	Timeout    int       `json:"timeout_seconds,omitempty"`
	Revision   string    `json:"revision,omitempty"`
	Resolve    []string  `json:"resolve,omitempty"`
}

type WorkspaceResult = workspace.Report

func (r Request) IsWorkspace() bool { return r.Op == WorkspaceSave || r.Op == WorkspaceSync }

type Result struct {
	// TakeReply transfers the single shutdown connection to the guest's PID 1.
	TakeReply   func(net.Conn) error `json:"-"`
	ExecutionID string               `json:"execution_id,omitempty"`
	// AfterSend is local to the serving process. Guest shutdown needs to send
	// its completed sync acknowledgement before PID 1 shuts down the transport.
	AfterSend      func()           `json:"-"`
	ExitCode       int              `json:"exit_code"`
	Stdout         string           `json:"stdout,omitempty"`
	Stderr         string           `json:"stderr,omitempty"`
	TimedOut       bool             `json:"timed_out"`
	OutcomeUnknown bool             `json:"outcome_unknown,omitempty"`
	Truncated      bool             `json:"truncated"`
	Data           []byte           `json:"data,omitempty"`
	Error          string           `json:"error,omitempty"`
	Workspace      *WorkspaceResult `json:"workspace,omitempty"`
}

func ProcessResult(r process.Result) Result {
	return Result{ExitCode: r.ExitCode, Stdout: r.Stdout, Stderr: r.Stderr, TimedOut: r.TimedOut, Truncated: r.Truncated}
}

func (r Request) ValidateTool() error {
	if IsProcessOp(r.Op) {
		return r.validateProcess()
	}
	switch r.Op {
	case WorkspaceSave, WorkspaceSync:
		if (r.Revision != "") != (len(r.Resolve) > 0) || (r.Revision != "" && !taskid.Valid(r.Revision)) {
			return errors.New("conflict resolution requires paths and their observed revision")
		}
		for _, p := range r.Resolve {
			if p == "." || !fs.ValidPath(p) || slices.Contains([]byte(p), 0) {
				return errors.New("expected a workspace-relative conflict path")
			}
		}
	case OpExec:
		if len(r.Args) == 0 || r.Args[0] == "" {
			return errors.New("exec requires an argument vector")
		}
		if r.Timeout < 0 || r.Timeout > MaxTimeout {
			return fmt.Errorf("timeout must be 0..%d seconds", MaxTimeout)
		}
		if r.WorkingDir != "" && (!filepath.IsAbs(r.WorkingDir) || filepath.Clean(r.WorkingDir) != r.WorkingDir) {
			return errors.New("working directory must be clean and absolute")
		}
		for _, pair := range r.Env {
			k, _, ok := strings.Cut(pair, "=")
			if !ok || k == "" || strings.ContainsRune(pair, 0) {
				return errors.New("invalid execution environment")
			}
		}
	case OpRead, OpWrite:
		if r.Path == "." || !filepath.IsLocal(r.Path) {
			return errors.New("expected a file path relative to /workspace")
		}
		if len(r.Data) > MaxFile {
			return errors.New("file exceeds 8 MiB")
		}
	case OpTree:
		if !fs.ValidPath(r.Path) || len(r.Cursor) > 255 || strings.ContainsAny(r.Cursor, "/\x00") {
			return errors.New("expected a workspace-relative directory")
		}
	case OpLogs:
	case OpLog:
		if !taskid.Valid(r.Path) {
			return errors.New("invalid execution ID")
		}
	default:
		return ErrUnknownTool
	}
	return nil
}

type Handler func(context.Context, Request) (Result, error)

func Serve(l net.Listener, handler Handler, workspaceFiles http.Handler, stage ...http.Handler) *http.Server {
	srv := NewServer(handler, workspaceFiles, stage...)
	go srv.Serve(l)
	return srv
}

func NewServer(handler Handler, workspaceFiles http.Handler, stage ...http.Handler) *http.Server {
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == StagePath && len(stage) > 0 && stage[0] != nil {
			_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
			stage[0].ServeHTTP(w, r)
			return
		}
		if r.URL.Path == WorkspaceFilesPath && workspaceFiles != nil {
			_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
			workspaceFiles.ServeHTTP(w, r)
			return
		}
		if r.Method != "POST" || r.URL.Path != "/call" {
			http.NotFound(w, r)
			return
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxMessage))
		decoder.DisallowUnknownFields()
		var req Request
		if err := decoder.Decode(&req); err != nil {
			http.Error(w, "invalid or oversized request", 400)
			return
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			http.Error(w, "invalid request framing", 400)
			return
		}
		if req.Op == OpExec && r.Header.Get("Accept") == ExecStreamType {
			ServeExecStream(r.Context(), w, func(ctx context.Context, stdout, stderr io.Writer) any {
				req.Stdout, req.Stderr = stdout, stderr
				res, err := handler(ctx, req)
				if err != nil {
					res.Error = err.Error()
				}
				return res
			})
			return
		}
		res, err := handler(r.Context(), req)
		if err != nil {
			res = Result{Error: err.Error()}
		}
		if res.TakeReply != nil {
			conn, _, e := http.NewResponseController(w).Hijack()
			if e == nil {
				defer conn.Close()
				if e = res.TakeReply(conn); e != nil {
					fmt.Fprint(conn, "HTTP/1.1 500 Internal Server Error\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		data, err := json.Marshal(res)
		if err != nil {
			http.Error(w, "invalid result", 500)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if _, err = w.Write(data); err == nil && res.AfterSend != nil {
			if http.NewResponseController(w).Flush() == nil {
				res.AfterSend()
			}
		}
	})
	srv.Handler = tracecontext.Handler("guest.request", srv.Handler)
	return srv
}

type Dial func(context.Context) (net.Conn, error)
type Client struct{ http *http.Client }

func NewClient(dial Dial) *Client {
	t := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }}
	return &Client{&http.Client{Transport: tracecontext.Transport{Base: t, Name: "guest.request"}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func LocalTool(id string) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		path, err := netutil.ToolsSocket(id)
		if err != nil {
			return Result{}, err
		}
		return Local(path).Call(ctx, req)
	}
}

func Local(path string) *Client {
	return NewClient(func(ctx context.Context) (net.Conn, error) { return (&net.Dialer{}).DialContext(ctx, "unix", path) })
}

func (c *Client) Call(ctx context.Context, r Request) (Result, error) {
	var out Result
	body, err := json.Marshal(r)
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://sandbox/call", bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	attachGuestCaches(ctx, req.Header)
	if r.Streaming() {
		req.Header.Set("Accept", ExecStreamType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return out, fmt.Errorf("sandbox protocol: %s", resp.Status)
	}
	if resp.Header.Get("Content-Type") == ExecStreamType {
		if err = ReadExecStream(resp.Body, r.Stdout, r.Stderr, &out); err != nil {
			return out, err
		}
	} else {
		raw, err := safefs.ReadLimited(resp.Body, MaxMessage)
		if err != nil {
			return out, err
		}
		if err = json.Unmarshal(raw, &out); err != nil {
			return out, err
		}
	}
	if out.Error != "" {
		for _, known := range []error{ErrUnknownTool, ErrProcessNotFound, ErrProcessCapacity, ErrActiveProcesses} {
			if out.Error == known.Error() {
				return out, known
			}
		}
		return out, errors.New(out.Error)
	}
	return out, nil
}
