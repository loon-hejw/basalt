package tools

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/hejw/basalt/internal/rpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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
			r.Op, r.Path = rpc.OpTree, q.Get("path")
			if r.Path == "" {
				r.Path = "."
			}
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
	for _, resource := range []mcp.Resource{
		{Name: "workspace", Title: "Workspace directory", URI: base + "workspace", Description: "Directory entries under /workspace. Read a subdirectory using the workspace template."},
		{Name: "logs", Title: "Execution logs", URI: base + "logs", Description: "Completed commands in this sandbox, indexed by execution ID."},
	} {
		resource.MIMEType = "application/json"
		s.AddResource(&resource, read)
	}
	for _, resource := range []mcp.ResourceTemplate{
		{Name: "workspace-directory", URITemplate: base + "workspace{?path,after}"},
		{Name: "execution-log-page", URITemplate: base + "logs{?after}"},
		{Name: "execution-log", URITemplate: base + "logs/{id}"},
	} {
		resource.MIMEType = "application/json"
		s.AddResourceTemplate(&resource, read)
	}
}
