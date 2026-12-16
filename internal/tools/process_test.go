package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/hejw/basalt/internal/rpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPProcessBytesMatchOutputSchema(t *testing.T) {
	const id = "000000000000111111111111"
	result := rpc.ProcessPage{Info: rpc.ProcessInfo{ID: id, State: "running"}, Next: 2, End: 2,
		Frames: []rpc.ProcessFrame{{Channel: "stdout", Data: []byte{0, 255}}}}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	call := func(_ context.Context, req rpc.Request) (rpc.Result, error) {
		if req.Op != rpc.OpProcessRead || req.ProcessID != id {
			t.Errorf("unexpected request %+v", req)
		}
		return rpc.Result{Data: data}, nil
	}
	ctx := t.Context()
	server := Server(call, false, id)
	AddProcessTools(server, call)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	session, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	out, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "read_process_output", Arguments: map[string]any{"process_id": id}})
	if err != nil || out.IsError {
		t.Fatalf("read_process_output: %+v, %v", out, err)
	}
	raw, err := json.Marshal(out.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var got rpc.ProcessPage
	if err := json.Unmarshal(raw, &got); err != nil || len(got.Frames) != 1 || string(got.Frames[0].Data) != "\x00\xff" {
		t.Fatalf("MCP output %s, %v", raw, err)
	}
}
