package tools

import (
	"context"
	"encoding/json"

	"github.com/hejw/basalt/internal/rpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// AddProcessTools exposes process handles only on runtimes that can own them.
func AddProcessTools(s *mcp.Server, call rpc.Handler) {
	type start struct {
		Args       []string `json:"args"`
		Env        []string `json:"env,omitempty"`
		WorkingDir string   `json:"working_dir,omitempty"`
		Timeout    int      `json:"timeout_seconds,omitempty"`
		PTY        bool     `json:"pty,omitempty"`
	}
	type target struct {
		ID string `json:"process_id"`
	}
	type read struct {
		ID     string `json:"process_id"`
		Offset int64  `json:"offset,omitempty"`
	}
	// MCP validates the marshaled response. Binary frame data is base64 JSON text.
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
	invoke := func(ctx context.Context, req rpc.Request, dest any) error {
		res, err := call(ctx, req)
		if err != nil {
			return err
		}
		return json.Unmarshal(res.Data, dest)
	}
	mcp.AddTool(s, &mcp.Tool{Name: "start_process", Description: "Start a background process in this sandbox and return its handle."}, func(ctx context.Context, _ *mcp.CallToolRequest, a start) (*mcp.CallToolResult, rpc.ProcessInfo, error) {
		var info rpc.ProcessInfo
		err := invoke(ctx, rpc.Request{Op: rpc.OpProcessStart, Args: a.Args, Env: a.Env, WorkingDir: a.WorkingDir, Timeout: a.Timeout, PTY: a.PTY}, &info)
		return nil, info, err
	})
	mcp.AddTool(s, &mcp.Tool{Name: "stop_process", Description: "Send TERM to a background process in this sandbox."}, func(ctx context.Context, _ *mcp.CallToolRequest, a target) (*mcp.CallToolResult, rpc.ProcessInfo, error) {
		var info rpc.ProcessInfo
		err := invoke(ctx, rpc.Request{Op: rpc.OpProcessSignal, ProcessID: a.ID, Signal: "TERM"}, &info)
		return nil, info, err
	})
	mcp.AddTool(s, &mcp.Tool{Name: "read_process_output", Description: "Read output starting at a byte offset. Use next for the following page."}, func(ctx context.Context, _ *mcp.CallToolRequest, a read) (*mcp.CallToolResult, output, error) {
		var page output
		err := invoke(ctx, rpc.Request{Op: rpc.OpProcessRead, ProcessID: a.ID, Offset: a.Offset}, &page)
		return nil, page, err
	})
}
