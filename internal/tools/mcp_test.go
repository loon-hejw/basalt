package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hejw/basalt/internal/rpc"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestMCPProgressBeforeExitAndScopedResources(t *testing.T) {
	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			dir := t.TempDir()
			ws := filepath.Join(dir, "workspace")
			must(t, os.MkdirAll(filepath.Join(ws, "pkg"), 0700))
			must(t, os.WriteFile(filepath.Join(ws, "pkg", "main.go"), []byte("package p"), 0600))
			root, err := os.OpenRoot(ws)
			must(t, err)
			defer root.Close()

			const sid = "aaaabbbbccccddddeeeeffff"
			first := make(chan struct{})
			var once sync.Once
			handler := func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
				switch r.Op {
				case rpc.OpTree:
					return rpc.DirectoryTree(root, r, nil)
				case rpc.OpLog, rpc.OpLogs:
					return rpc.ExecutionLogs(dir, r)
				}
				return rpc.RecordExec(dir, func() (rpc.Result, error) {
					if r.Stdout != nil {
						if _, e := io.WriteString(r.Stdout, "compiling"); e != nil {
							return rpc.Result{}, e
						}
						select {
						case <-first:
						case <-ctx.Done():
							return rpc.Result{}, ctx.Err()
						}
						_, _ = io.WriteString(r.Stderr, "warning")
					}
					return rpc.Result{ExitCode: 17, Stdout: "compiling", Stderr: "warning"}, nil
				})
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, &mcp.ClientOptions{
				ProgressNotificationHandler: func(_ context.Context, r *mcp.ProgressNotificationClientRequest) {
					if r.Params.ProgressToken == "build" && strings.Contains(r.Params.Message, "compiling") {
						once.Do(func() { close(first) })
					}
				},
			})
			var ct mcp.Transport
			if transport == "stdio" {
				cr, sw := io.Pipe()
				sr, cw := io.Pipe()
				ss, err := Server(handler, false, sid).Connect(ctx, StdioTransport(sr, sw), nil)
				must(t, err)
				defer ss.Close()
				ct = StdioTransport(cr, cw)
			} else {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					stream, err := ProgressRequest(w, r)
					if err != nil {
						http.Error(w, err.Error(), 400)
						return
					}
					mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return Server(handler, false, sid) }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: !stream}).ServeHTTP(w, r)
				}))
				defer server.Close()
				ct = &mcp.StreamableClientTransport{Endpoint: server.URL, HTTPClient: server.Client(), DisableStandaloneSSE: true}
			}
			cs, err := client.Connect(ctx, ct, nil)
			must(t, err)
			defer cs.Close()
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Meta: mcp.Meta{"progressToken": "build"}, Arguments: map[string]any{"args": []string{"make"}}})
			must(t, err)
			buf, _ := json.Marshal(res.StructuredContent)
			var out rpc.Result
			if e := json.Unmarshal(buf, &out); e != nil || out.ExitCode != 17 || out.ExecutionID == "" {
				t.Fatalf("missing terminal result %s (%v)", buf, e)
			}
			listed, err := cs.ListResources(ctx, &mcp.ListResourcesParams{})
			if err != nil || len(listed.Resources) != 2 {
				t.Fatalf("resources: %v %v", listed, err)
			}
			for suffix, want := range map[string]string{"workspace": "pkg", "workspace?path=pkg": "main.go", "logs": out.ExecutionID, "logs/" + out.ExecutionID: "warning"} {
				r, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "basalt://sandbox/" + sid + "/" + suffix})
				if err != nil || len(r.Contents) == 0 || !strings.Contains(r.Contents[0].Text, want) {
					t.Fatalf("resource %s = %v %v", suffix, r, err)
				}
			}
			if _, err = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "basalt://sandbox/other/logs/" + out.ExecutionID}); err == nil {
				t.Fatal("other sandbox resource was available")
			}
			v, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Arguments: map[string]any{"args": []string{"test"}}})
			if err != nil || v.IsError {
				t.Fatalf("tokenless result %v %v", v, err)
			}
		})
	}
}

func TestMCPProcessBytesMatchOutputSchema(t *testing.T) {
	const id = "000000000000111111111111"
	data, err := json.Marshal(rpc.ProcessPage{
		Info:   rpc.ProcessInfo{ID: id, State: "running"},
		Next:   2,
		End:    2,
		Frames: []rpc.ProcessFrame{{Channel: "stdout", Data: []byte{0, 255}}},
	})
	must(t, err)
	call := func(_ context.Context, req rpc.Request) (rpc.Result, error) {
		if req.Op != rpc.OpProcessRead || req.ProcessID != id {
			t.Errorf("unexpected request %+v", req)
		}
		return rpc.Result{Data: data}, nil
	}
	ctx := t.Context()
	server := Server(call, false, id)
	AddProcessTools(server, call)
	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	must(t, err)
	defer ss.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	must(t, err)
	defer client.Close()
	out, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "read_process_output", Arguments: map[string]any{"process_id": id}})
	if err != nil || out.IsError {
		t.Fatalf("read_process_output: %+v, %v", out, err)
	}
	raw, err := json.Marshal(out.StructuredContent)
	must(t, err)
	var got rpc.ProcessPage
	if err := json.Unmarshal(raw, &got); err != nil || len(got.Frames) != 1 || string(got.Frames[0].Data) != "\x00\xff" {
		t.Fatalf("MCP output %s, %v", raw, err)
	}
}

func TestStdioPastedFrames(t *testing.T) {
	const initParams = `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"terminal-check","version":"1"}}`
	const init = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":` + initParams + `}`
	params := `{"name":"write_file","arguments":{"path":"out","text":"` + strings.Repeat("x", 70<<10) + `  "}}`
	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":` + params + `}`
	conn, err := StdioTransport(io.NopCloser(strings.NewReader(init+" \n"+call+" \t\r\n"+init+" extra\n")), nil).Connect(t.Context())
	must(t, err)
	defer conn.Close()
	for _, want := range []string{initParams, params} {
		msg, err := conn.Read(t.Context())
		must(t, err)
		if req, ok := msg.(*jsonrpc.Request); !ok || string(req.Params) != want {
			t.Fatal("request parameters changed while reading a padded frame")
		}
	}
	if _, err := conn.Read(t.Context()); err == nil {
		t.Fatal("accepted non-whitespace after a JSON message")
	}
}
