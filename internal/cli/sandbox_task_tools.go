//go:build darwin || linux

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/tools"
	"github.com/hejw/basalt/internal/workspace"
)

type exitStatus int

func (s exitStatus) Error() string { return fmt.Sprintf("task exited with status %d", s) }

func workspaceCLI(ctx context.Context, streams driver.JobIO, args []string, handler func(string) rpc.Handler) error {
	if len(args) < 3 || !taskid.Valid(args[2]) {
		return errors.New(workspaceCommands)
	}
	req := rpc.Request{}
	switch args[1] {
	case "save":
		req.Op = rpc.WorkspaceSave
	case "sync":
		req.Op = rpc.WorkspaceSync
	default:
		return errors.New(workspaceCommands)
	}
	flags := flag.NewFlagSet("workspace "+args[1], flag.ContinueOnError)
	flags.SetOutput(streams.Stderr)
	flags.StringVar(&req.Revision, "revision", "", "observed conflict revision")
	flags.Func("resolve", "resolve this path using the draft (save) or published version (sync)", func(s string) error { req.Resolve = append(req.Resolve, s); return nil })
	if err := flags.Parse(args[3:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New(workspaceCommands)
	}
	if err := req.ValidateTool(); err != nil {
		return err
	}
	r, err := handler(args[2])(ctx, req)
	if err != nil {
		return err
	}
	if r.Workspace == nil {
		return errors.New("missing workspace response")
	}
	if err = json.NewEncoder(streams.Stdout).Encode(r.Workspace); err != nil {
		return err
	}
	if r.Workspace.Rejected() {
		return exitStatus(2)
	}
	return nil
}

func taskTools(ctx context.Context, streams driver.JobIO, args []string, call rpc.Handler, workspaceEnabled bool, help string) error {
	switch args[0] {
	case "exec":
		if len(args) < 3 {
			return errors.New(help)
		}
		argv := args[2:]
		if argv[0] == "--" {
			argv = argv[1:]
		}
		req := rpc.Request{Op: rpc.OpExec, Args: argv}
		if err := req.ValidateTool(); err != nil {
			return err
		}
		result, err := call(ctx, req)
		if err != nil {
			return err
		}
		if _, err = fmt.Fprint(streams.Stdout, result.Stdout); err != nil {
			return err
		}
		if _, err = fmt.Fprint(streams.Stderr, result.Stderr); err != nil {
			return err
		}
		if result.Truncated {
			fmt.Fprintln(streams.Stderr, "sandbox output truncated")
		}
		if result.TimedOut {
			return exitStatus(124)
		}
		if result.ExitCode != 0 {
			return exitStatus(result.ExitCode)
		}
		return nil
	case "mcp":
		if len(args) != 2 {
			return errors.New(help)
		}
		server := tools.Server(call, workspaceEnabled, args[1])
		caps, err := call(ctx, rpc.Request{Op: rpc.OpProcessCapabilities})
		if err == nil && caps.Stdout == rpc.ProcessCapability {
			tools.AddProcessTools(server, call)
		}
		return server.Run(ctx, tools.StdioTransport(streams.Stdin, streams.Stdout))
	case "put":
		if len(args) != 4 {
			return errors.New(help)
		}
		return putFile(ctx, call, args[2], args[3])
	case "get":
		if len(args) != 4 {
			return errors.New(help)
		}
		return getFile(ctx, call, args[2], args[3])
	}
	return errors.New(help)
}

func workspaceFlags(fs *flag.FlagSet, r *workspace.Ref) {
	fs.StringVar(&r.Name, "workspace", "", "persistent project workspace ID")
	fs.StringVar(&r.Tenant, "tenant", "", "tenant from the trusted calling application")
	fs.StringVar(&r.Owner, "owner", "", "user from the trusted calling application")
}

func putFile(ctx context.Context, call rpc.Handler, local, remote string) error {
	f, e := os.Open(local)
	if e != nil {
		return e
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		return e
	}
	if !info.Mode().IsRegular() {
		return errors.New("expected a regular input file")
	}
	data, e := safefs.ReadLimited(f, rpc.MaxFile)
	if e != nil {
		return e
	}
	_, e = call(ctx, rpc.Request{Op: rpc.OpWrite, Path: remote, Data: data})
	return e
}

func getFile(ctx context.Context, call rpc.Handler, remote, local string) error {
	r, e := call(ctx, rpc.Request{Op: rpc.OpRead, Path: remote})
	if e != nil {
		return e
	}
	f, e := os.OpenFile(local, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(r.Data)
	if e = errors.Join(e, f.Close()); e != nil {
		return errors.Join(e, os.Remove(local))
	}
	return nil
}
