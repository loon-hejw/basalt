// Package rpc is the bounded RPC shared by the host and the guest.
package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/filetree"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/process"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/tracecontext"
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
	OpPolicy          = "configure_policy_v1"
	OpInstall         = "install-packages"
	OpCacheDigest     = "dependency-cache-digest"

	OpWorkspaceEnabled = "project_enabled"
	OpWorkspacePrepare = "project_prepare"
	WorkspaceFilesPath = "/project-files"
	WorkspaceSave      = "workspace_save"
	WorkspaceSync      = "workspace_sync"

	Workspace           = "/workspace"
	AgentPort           = 7000
	ProxyPort           = 7001
	BaseHeader          = "X-Basalt-Base"
	GuestCachePath      = "/dependency-cache/v2/"
	GuestCacheSeqHeader = "X-Basalt-Cache-Seq"
	guestCacheHeader    = "X-Basalt-Guest-Caches"
	ExecStreamType      = "application/vnd.basalt.exec-ndjson"

	MaxFile    = safefs.MaxFile
	MaxOutput  = process.MaxOutput
	MaxMessage = 12 << 20
	MaxTimeout = 600
)

var (
	ErrUnknownTool = errors.New("unknown tool")
	packageName    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,127}$`)
)

type WorkspaceResult = workspace.Report

type GuestImage struct {
	Writable   bool     `json:"-"`
	Env        []string `json:"env,omitempty"`
	WorkingDir string   `json:"working_dir,omitempty"`
	Args       []string `json:"args,omitempty"`
}

type GuestPolicy struct {
	Policy *policy.Policy `json:"policy"`
	CA     []byte         `json:"ca,omitempty"`
}

type PostRestore struct {
	Entropy  []byte `json:"entropy"`
	UnixNano int64  `json:"unix_nano"`
	CacheSeq uint64 `json:"cache_seq"`
	CA       []byte `json:"ca,omitempty"`
}

type GuestCache struct {
	Lease    string `json:"lease"`
	Tool     string `json:"tool"`
	ReadOnly bool   `json:"readonly,omitempty"`
	Seq      uint64 `json:"-"`
}

func (c GuestCache) Valid() bool {
	return taskid.Valid(c.Lease) && (cachemount.Mount{Tool: c.Tool}).Variable() != ""
}

type Request struct {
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

func (r Request) IsWorkspace() bool { return r.Op == WorkspaceSave || r.Op == WorkspaceSync }
func (r Request) Streaming() bool   { return r.Op == OpExec && (r.Stdout != nil || r.Stderr != nil) }

type Result struct {
	TakeReply      func(net.Conn) error `json:"-"`
	ExecutionID    string               `json:"execution_id,omitempty"`
	AfterSend      func()               `json:"-"`
	ExitCode       int                  `json:"exit_code"`
	Stdout         string               `json:"stdout,omitempty"`
	Stderr         string               `json:"stderr,omitempty"`
	TimedOut       bool                 `json:"timed_out"`
	OutcomeUnknown bool                 `json:"outcome_unknown,omitempty"`
	Truncated      bool                 `json:"truncated"`
	Data           []byte               `json:"data,omitempty"`
	Error          string               `json:"error,omitempty"`
	Workspace      *WorkspaceResult     `json:"workspace,omitempty"`
}

func ProcessResult(r process.Result) Result {
	return Result{ExitCode: r.ExitCode, Stdout: r.Stdout, Stderr: r.Stderr, TimedOut: r.TimedOut, Truncated: r.Truncated}
}

func ValidatePackages(names []string) error {
	if len(names) == 0 || len(names) > 64 {
		return errors.New("install requires 1 to 64 package names")
	}
	for _, n := range names {
		if !packageName.MatchString(n) {
			return errors.New("invalid repository package name")
		}
	}
	return nil
}

func UpdateWorkspace(ctx context.Context, store workspace.Revisions, view workspace.View, r Request) (Result, error) {
	if !r.IsWorkspace() {
		return Result{}, ErrUnknownTool
	}
	if err := r.ValidateTool(); err != nil {
		return Result{}, err
	}
	report, err := workspace.Update(ctx, store, view, workspace.Change{Save: r.Op == WorkspaceSave, Revision: r.Revision, Resolve: r.Resolve})
	return Result{Workspace: report}, err
}

func (r Request) ValidateTool() error {
	if IsProcessOp(r.Op) {
		return r.validateProcess()
	}
	if IsGUIOp(r.Op) {
		return r.validateGUI()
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
			if k, _, ok := strings.Cut(pair, "="); !ok || k == "" || strings.ContainsRune(pair, 0) {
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
type Dial func(context.Context) (net.Conn, error)
type Client struct{ http *http.Client }
type cachesKey struct{}

func WithGuestCaches(ctx context.Context, caches []GuestCache) context.Context {
	return context.WithValue(ctx, cachesKey{}, caches)
}
func GuestCaches(ctx context.Context) []GuestCache {
	c, _ := ctx.Value(cachesKey{}).([]GuestCache)
	return c
}
func attachGuestCaches(ctx context.Context, headers http.Header) {
	if c := GuestCaches(ctx); len(c) > 0 {
		raw, _ := json.Marshal(c)
		headers.Set(guestCacheHeader, string(raw))
	}
}

func cloneHeader(h http.Header) http.Header {
	if h == nil {
		return make(http.Header)
	}
	return h.Clone()
}

func doHTTP(ctx context.Context, hc *http.Client, method, url string, hdr http.Header, body io.Reader, errPrefix string, errLimit int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	if hdr != nil {
		req.Header = hdr
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, errLimit))
		return nil, fmt.Errorf("%s: %s: %s", errPrefix, resp.Status, strings.TrimSpace(string(b)))
	}
	return resp, nil
}

func pipeStream(produce func(io.Writer) error, consume func(io.Reader) error) error {
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := produce(w)
		w.CloseWithError(err)
		done <- err
	}()
	err := consume(r)
	r.CloseWithError(err)
	return errors.Join(err, <-done)
}

func readFrameStream(r io.Reader, stdout, stderr io.Writer, onOther func(frame) (bool, error), eofErr func(error) error) error {
	lines := bufio.NewScanner(r)
	lines.Buffer(make([]byte, 32<<10), MaxMessage)
	for lines.Scan() {
		var f frame
		if err := json.Unmarshal(lines.Bytes(), &f); err != nil {
			return err
		}
		var dst io.Writer
		switch f.Channel {
		case "stdout":
			dst = stdout
		case "stderr":
			dst = stderr
		default:
			if done, err := onOther(f); done || err != nil {
				return err
			}
			continue
		}
		if dst != nil {
			if _, err := dst.Write(f.Data); err != nil {
				return err
			}
		}
	}
	return eofErr(lines.Err())
}

func ServeExecStream(ctx context.Context, w http.ResponseWriter, run func(context.Context, io.Writer, io.Writer) any) {
	w.Header().Set("Content-Type", ExecStreamType)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	o := &output{w: w, cancel: cancel}
	if b, err := json.Marshal(run(ctx, channel{o, "stdout"}, channel{o, "stderr"})); err == nil {
		_ = o.send(frame{Channel: "result", Result: b})
	}
}

func StreamTool(ctx context.Context, w http.ResponseWriter, run func(context.Context, io.Writer, io.Writer) (Result, error)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w.Header().Set("Content-Type", ExecStreamType)
	out := &output{w: w, cancel: cancel}
	res, err := run(ctx, channel{out, "stdout"}, channel{out, "stderr"})
	out.mu.Lock()
	defer out.mu.Unlock()
	if err != nil {
		if !out.sent {
			out.closed = true
			return err
		}
		res.Error, res.OutcomeUnknown = err.Error(), true
	}
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	if err = out.sendLocked(frame{Channel: "result", Result: b}); err != nil {
		panic(http.ErrAbortHandler)
	}
	return nil
}

func ReadExecStream(r io.Reader, stdout, stderr io.Writer, result any) error {
	return readFrameStream(r, stdout, stderr, func(f frame) (bool, error) {
		if f.Channel != "result" {
			return true, fmt.Errorf("unexpected exec stream channel %q", f.Channel)
		}
		if len(f.Result) == 0 || string(f.Result) == "null" {
			return true, errors.New("exec outcome unknown: missing terminal result")
		}
		return true, json.Unmarshal(f.Result, result)
	}, func(err error) error {
		return errors.Join(errors.New("exec outcome unknown after disconnect; command was not replayed"), err)
	})
}

func Serve(l net.Listener, handler Handler, workspaceFiles http.Handler, stage ...http.Handler) *http.Server {
	srv := NewServer(handler, workspaceFiles, stage...)
	go srv.Serve(l)
	return srv
}

func NewServer(handler Handler, workspaceFiles http.Handler, stage ...http.Handler) *http.Server {
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	srv.Handler = tracecontext.Handler("guest.request", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		if r.Method != http.MethodPost || r.URL.Path != "/call" {
			http.NotFound(w, r)
			return
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxMessage))
		dec.DisallowUnknownFields()
		var req Request
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "invalid or oversized request", 400)
			return
		}
		if err := dec.Decode(new(any)); err != io.EOF {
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
			if conn, _, e := http.NewResponseController(w).Hijack(); e == nil {
				defer conn.Close()
				if res.TakeReply(conn) != nil {
					fmt.Fprint(conn, "HTTP/1.1 500 Internal Server Error\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
				}
			}
			return
		}
		data, err := json.Marshal(res)
		if err != nil {
			http.Error(w, "invalid result", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if _, err = w.Write(data); err == nil && res.AfterSend != nil && http.NewResponseController(w).Flush() == nil {
			res.AfterSend()
		}
	}))
	return srv
}

func WithGuestCacheRoutes(next, transfer http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, GuestCachePath) {
			_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
			transfer.ServeHTTP(w, r)
			return
		}
		if raw := r.Header.Get(guestCacheHeader); raw != "" {
			var c []GuestCache
			if err := json.Unmarshal([]byte(raw), &c); err != nil || len(c) > 3 {
				http.Error(w, "invalid guest cache mounts", 400)
				return
			}
			seen := map[string]bool{}
			for _, m := range c {
				if !m.Valid() || seen[m.Tool] {
					http.Error(w, "invalid guest cache mount", 400)
					return
				}
				seen[m.Tool] = true
			}
			r = r.WithContext(WithGuestCaches(r.Context(), c))
		}
		next.ServeHTTP(w, r)
	})
}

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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://sandbox/call", bytes.NewReader(body))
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

func (c *Client) CacheTransfer(ctx context.Context, method string, cache GuestCache, limit int64, body io.Reader) (io.ReadCloser, error) {
	if !cache.Valid() {
		return nil, errors.New("invalid guest cache mount")
	}
	hdr := http.Header{StageLimitHeader: {strconv.FormatInt(limit, 10)}}
	if method == http.MethodPut || method == http.MethodDelete {
		hdr.Set(GuestCacheSeqHeader, strconv.FormatUint(cache.Seq, 10))
	}
	resp, err := doHTTP(ctx, c.http, method, "http://sandbox"+GuestCachePath+cache.Lease+"/"+cache.Tool, hdr, body, "guest cache "+method, 1024)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (c *Client) projectFiles(ctx context.Context, method, rev string, data io.Reader) (*http.Response, error) {
	return doHTTP(ctx, c.http, method, "http://sandbox"+WorkspaceFilesPath, http.Header{BaseHeader: {rev}}, data, "guest workspace", 4096)
}

func (c *Client) Export(ctx context.Context, f *os.File) (string, error) {
	resp, err := c.projectFiles(ctx, http.MethodGet, "", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	base := resp.Header.Get(BaseHeader)
	if base != "" && !taskid.Valid(base) {
		return "", errors.New("invalid guest workspace base")
	}
	return base, filetree.CopyLimited(f, resp.Body, filetree.DefaultArchiveBytes)
}

func (c *Client) Install(ctx context.Context, f *os.File, rev string) error {
	resp, err := c.projectFiles(ctx, http.MethodPut, rev, struct{ io.Reader }{f})
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (c *Client) ForwardWorkspace(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		http.Error(w, "expected GET or PUT", http.StatusMethodNotAllowed)
		return
	}
	resp, err := c.projectFiles(r.Context(), r.Method, r.Header.Get(BaseHeader), r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.Header().Set(BaseHeader, resp.Header.Get(BaseHeader))
	if _, err = io.Copy(w, resp.Body); err != nil {
		panic(http.ErrAbortHandler)
	}
}
