package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/hejw/basalt/internal/rpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type (
	execArgs struct {
		Args    []string `json:"args" jsonschema:"Executable followed by its arguments, run in the task workspace"`
		Timeout int      `json:"timeout_seconds,omitempty" jsonschema:"Wall time limit in seconds (default 120, maximum 600)"`
	}
	readArgs      struct{ Path string `json:"path" jsonschema:"File relative to the task workspace"` }
	writeArgs     struct {
		Path string `json:"path"`
		Text string `json:"text"`
	}
	fileResult    struct{ Text string `json:"text"` }
	workspaceArgs   struct {
		Revision string   `json:"revision,omitempty" jsonschema:"Published revision observed in a conflict response"`
		Resolve  []string `json:"resolve,omitempty" jsonschema:"Conflicting paths explicitly resolved against that revision"`
	}
	browserInfoArgs   struct{ CDPPort int `json:"cdp_port,omitempty" jsonschema:"Loopback CDP port inside the sandbox (default 9222)"` }
	browserInfoResult struct {
		CDPPort int    `json:"cdp_port"`
		Version string `json:"version_json,omitempty"`
	}
)

func addJSONTool[T any](s *mcp.Server, call rpc.Handler, name, desc, op string) {
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc}, func(ctx context.Context, _ *mcp.CallToolRequest, a T) (*mcp.CallToolResult, rpc.Result, error) {
		raw, _ := json.Marshal(a)
		r, err := call(ctx, rpc.Request{Op: op, Data: raw})
		return nil, r, err
	})
}

func addDecodeTool[A, R any](s *mcp.Server, call rpc.Handler, name, desc string, build func(A) rpc.Request) {
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: desc}, func(ctx context.Context, _ *mcp.CallToolRequest, a A) (*mcp.CallToolResult, R, error) {
		var out R
		res, err := call(ctx, build(a))
		if err == nil {
			err = json.Unmarshal(res.Data, &out)
		}
		return nil, out, err
	})
}

func Server(call rpc.Handler, projectEnabled bool, sandboxID string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "basalt-sandbox", Version: "1.0.0"}, nil)
	addResources(s, call, sandboxID)
	addBrowserTools(s, call)
	addJSONTool[rpc.GUIScreenshotRequest](s, call, "gui_screenshot", "Capture a screenshot from a Linux/Windows desktop or Android mobile sandbox.", rpc.OpGUIScreenshot)
	addJSONTool[rpc.GUIPointerRequest](s, call, "gui_pointer", "Perform a mouse click, move, drag, or scroll action on a desktop sandbox.", rpc.OpGUIPointer)
	addJSONTool[rpc.GUIKeyboardRequest](s, call, "gui_keyboard", "Type text or press key combinations on a desktop or mobile sandbox.", rpc.OpGUIKeyboard)
	addJSONTool[rpc.GUITouchRequest](s, call, "gui_touch", "Perform touch tap, long_press, swipe, or Android keyevent on a mobile sandbox.", rpc.OpGUITouch)
	addJSONTool[rpc.GUIUITreeRequest](s, call, "gui_ui_tree", "Query the normalized accessibility / view hierarchy tree of a desktop or mobile sandbox.", rpc.OpGUIUITree)

	mcp.AddTool(s, &mcp.Tool{Name: "exec", Description: "Run an executable in the isolated task workspace. Use .venv/bin/python for the task's Python environment or bash -c for shell syntax."}, func(ctx context.Context, req *mcp.CallToolRequest, a execArgs) (*mcp.CallToolResult, rpc.Result, error) {
		cmd := rpc.Request{Op: rpc.OpExec, Args: a.Args, Timeout: a.Timeout}
		if token := req.Params.GetProgressToken(); token != nil {
			p := newProgress(ctx, func(n int, msg string) error {
				return req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: float64(n), Message: msg})
			})
			cmd.Stdout, cmd.Stderr = p.writer("stdout"), p.writer("stderr")
			defer p.finish()
		}
		r, err := call(ctx, cmd)
		return nil, r, err
	})
	mcp.AddTool(s, &mcp.Tool{Name: "read_file", Description: "Read a UTF-8 text file in this task's workspace."}, func(ctx context.Context, _ *mcp.CallToolRequest, a readArgs) (*mcp.CallToolResult, fileResult, error) {
		r, err := call(ctx, rpc.Request{Op: rpc.OpRead, Path: a.Path})
		if err == nil && !utf8.Valid(r.Data) {
			err = errors.New("file is not UTF-8; use operator get for binary data")
		}
		return nil, fileResult{string(r.Data)}, err
	})
	mcp.AddTool(s, &mcp.Tool{Name: "write_file", Description: "Write a UTF-8 text file in this task's workspace."}, func(ctx context.Context, _ *mcp.CallToolRequest, a writeArgs) (*mcp.CallToolResult, any, error) {
		if _, err := call(ctx, rpc.Request{Op: rpc.OpWrite, Path: a.Path, Data: []byte(a.Text)}); err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "written"}}}, nil, nil
	})
	if projectEnabled {
		for op, desc := range map[string]string{
			rpc.WorkspaceSave: "Publish this session's project files as one revision. For explicit conflict resolution, save chooses the local paths.",
			rpc.WorkspaceSync: "Fetch the latest project revision and preserve local edits. For explicit conflict resolution, sync chooses the published paths.",
		} {
			mcp.AddTool(s, &mcp.Tool{Name: op, Description: desc}, func(ctx context.Context, _ *mcp.CallToolRequest, a workspaceArgs) (*mcp.CallToolResult, *rpc.WorkspaceResult, error) {
				r, err := call(ctx, rpc.Request{Op: op, Revision: a.Revision, Resolve: a.Resolve})
				if err != nil {
					return nil, nil, err
				}
				if r.Workspace == nil {
					return nil, nil, errors.New("missing workspace result")
				}
				return &mcp.CallToolResult{IsError: r.Workspace.Rejected()}, r.Workspace, nil
			})
		}
	}
	return s
}

func addBrowserTools(s *mcp.Server, call rpc.Handler) {
	mcp.AddTool(s, &mcp.Tool{Name: "browser_info", Description: "Inspect the running Chromium CDP /json/version endpoint inside this browser sandbox."}, func(ctx context.Context, _ *mcp.CallToolRequest, a browserInfoArgs) (*mcp.CallToolResult, browserInfoResult, error) {
		port := cmp.Or(a.CDPPort, 9222)
		if port < 1 || port > 65535 || port == 3128 {
			return nil, browserInfoResult{}, fmt.Errorf("invalid cdp_port %d", port)
		}
		res, err := call(ctx, rpc.Request{
			Op:      rpc.OpExec,
			Args:    []string{"python3", "-c", "import urllib.request,sys; print(urllib.request.urlopen(sys.argv[1], timeout=5).read().decode())", fmt.Sprintf("http://127.0.0.1:%d/json/version", port)},
			Timeout: 10,
		})
		if err != nil {
			return nil, browserInfoResult{}, err
		}
		out := browserInfoResult{CDPPort: port, Version: res.Stdout}
		if json.Valid([]byte(res.Stdout)) {
			return nil, out, nil
		}
		return &mcp.CallToolResult{IsError: res.ExitCode != 0}, out, nil
	})
}

// AddProcessTools exposes process handles only on runtimes that can own them.
func AddProcessTools(s *mcp.Server, call rpc.Handler) {
	type start struct {
		Args       []string `json:"args"`
		Env        []string `json:"env,omitempty"`
		WorkingDir string   `json:"working_dir,omitempty"`
		Timeout    int      `json:"timeout_seconds,omitempty"`
		PTY        bool     `json:"pty,omitempty"`
	}
	type target struct{ ID string `json:"process_id"` }
	type read struct {
		ID     string `json:"process_id"`
		Offset int64  `json:"offset,omitempty"`
	}
	type frame struct {
		Channel string `json:"channel"`
		Offset  int64  `json:"offset"`
		Data    string `json:"data" jsonschema:"Base64-encoded output bytes"`
	}
	type output struct {
		rpc.ProcessInfo
		Earliest  int64   `json:"earliest"`
		Next      int64   `json:"next"`
		End       int64   `json:"end"`
		Truncated bool    `json:"truncated"`
		Frames    []frame `json:"frames"`
	}
	addDecodeTool[start, rpc.ProcessInfo](s, call, "start_process", "Start a background process in this sandbox and return its handle.", func(a start) rpc.Request {
		return rpc.Request{Op: rpc.OpProcessStart, Args: a.Args, Env: a.Env, WorkingDir: a.WorkingDir, Timeout: a.Timeout, PTY: a.PTY}
	})
	addDecodeTool[target, rpc.ProcessInfo](s, call, "stop_process", "Send TERM to a background process in this sandbox.", func(a target) rpc.Request {
		return rpc.Request{Op: rpc.OpProcessSignal, ProcessID: a.ID, Signal: "TERM"}
	})
	addDecodeTool[read, output](s, call, "read_process_output", "Read output starting at a byte offset. Use next for the following page.", func(a read) rpc.Request {
		return rpc.Request{Op: rpc.OpProcessRead, ProcessID: a.ID, Offset: a.Offset}
	})
}

func addResources(s *mcp.Server, call rpc.Handler, sandboxID string) {
	base := "basalt://sandbox/" + sandboxID + "/"
	read := func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		loc, ok := strings.CutPrefix(req.Params.URI, base)
		if !ok {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		location, query, _ := strings.Cut(loc, "?")
		q, err := url.ParseQuery(query)
		if err != nil {
			return nil, err
		}
		r := rpc.Request{Cursor: q.Get("after")}
		switch {
		case location == "workspace":
			r.Op, r.Path = rpc.OpTree, cmp.Or(q.Get("path"), ".")
		case location == "logs":
			r.Op = rpc.OpLogs
		case strings.HasPrefix(location, "logs/"):
			r.Op, r.Path = rpc.OpLog, strings.TrimPrefix(location, "logs/")
		default:
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		if err := r.ValidateTool(); err != nil {
			return nil, err
		}
		v, err := call(ctx, r)
		if err != nil {
			return nil, err
		}
		if len(v.Data) == 0 {
			return nil, errors.New("empty sandbox resource")
		}
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "application/json", Text: string(v.Data)}}}, nil
	}
	for _, res := range []mcp.Resource{
		{Name: "workspace", Title: "Workspace directory", URI: base + "workspace", MIMEType: "application/json", Description: "Directory entries under /workspace. Read a subdirectory using the workspace template."},
		{Name: "logs", Title: "Execution logs", URI: base + "logs", MIMEType: "application/json", Description: "Completed commands in this sandbox, indexed by execution ID."},
	} {
		s.AddResource(&res, read)
	}
	for _, tmpl := range []mcp.ResourceTemplate{
		{Name: "workspace-directory", URITemplate: base + "workspace{?path,after}", MIMEType: "application/json"},
		{Name: "execution-log-page", URITemplate: base + "logs{?after}", MIMEType: "application/json"},
		{Name: "execution-log", URITemplate: base + "logs/{id}", MIMEType: "application/json"},
	} {
		s.AddResourceTemplate(&tmpl, read)
	}
}
