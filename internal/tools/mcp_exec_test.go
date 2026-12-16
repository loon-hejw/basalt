package tools

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPProgressBeforeExitAndScopedResources(t *testing.T) {
	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			dir := t.TempDir()
			ws := filepath.Join(dir, "workspace")
			if err := os.MkdirAll(filepath.Join(ws, "pkg"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(ws, "pkg", "main.go"), []byte("package p"), 0600); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(ws)
			if err != nil {
				t.Fatal(err)
			}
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
				// Exercise newline-delimited IO, including the same stdio wrapper as the CLI.
				cr, sw := io.Pipe()
				sr, cw := io.Pipe()
				ss, err := Server(handler, false, sid).Connect(ctx, StdioTransport(sr, sw), nil)
				if err != nil {
					t.Fatal(err)
				}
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
			if err != nil {
				t.Fatal(err)
			}
			defer cs.Close()
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Meta: mcp.Meta{"progressToken": "build"}, Arguments: map[string]any{"args": []string{"make"}}})
			if err != nil {
				t.Fatal(err)
			}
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
				t.Fatal(fmt.Sprint("tokenless result ", v, " ", err))
			}
		})
	}
}
