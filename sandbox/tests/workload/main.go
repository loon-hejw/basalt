// workload exercises an installed sandbox through an actual stdio MCP client.
// Run it as the owning (non-root) operator on each compute node.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type client struct {
	ctx context.Context
	s   *mcp.ClientSession
}

func (c client) call(tool string, args, out any) error {
	r, err := c.s.CallTool(c.ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return err
	}
	if r.IsError {
		for _, v := range r.Content {
			if t, ok := v.(*mcp.TextContent); ok {
				return errors.New(t.Text)
			}
		}
		return errors.New("MCP tool failed")
	}
	if out == nil {
		return nil
	}
	b, err := json.Marshal(r.StructuredContent)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func (c client) command(script string, seconds int) (rpc.Result, error) {
	var r rpc.Result
	return r, c.call("exec", map[string]any{"args": []string{"/bin/bash", "-ec", script}, "timeout_seconds": seconds}, &r)
}

func (c client) success(script string) error {
	r, err := c.command(script, 180)
	if err != nil {
		return err
	}
	if r.ExitCode != 0 || r.TimedOut {
		return fmt.Errorf("guest exited %d: %s %s", r.ExitCode, r.Stdout, r.Stderr)
	}
	return nil
}

func test(phase, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cmd := exec.Command("basalt", "sandbox", "--driver", "microvm", "mcp", id)
	if node := os.Getenv("BASALT_LIMA_NODE"); node != "" {
		cmd = exec.Command("limactl", "shell", "--workdir=/", node, "--", "/usr/local/bin/basalt", "sandbox", "--driver", "microvm", "mcp", id)
	}
	s, err := mcp.NewClient(&mcp.Implementation{Name: "basalt-acceptance", Version: "1"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return err
	}
	defer s.Close()
	var names []string
	for t, err := range s.Tools(ctx, nil) {
		if err != nil {
			return err
		}
		names = append(names, t.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"exec", "read_file", "write_file"}) {
		return fmt.Errorf("unexpected tools %v", names)
	}
	c := client{ctx, s}
	switch phase {
	case "fresh":
		return c.success(`test ! -e /workspace/marker && test ! -e /home/sandbox/persistent && test -z "$(ip route show default)" && .venv/bin/python -c 'import sys; assert sys.prefix != sys.base_prefix'`)
	case "offline":
		return c.success(`test "$(id -u)" = 1000 && test "$PWD" = /workspace && test "$VIRTUAL_ENV" = /workspace/.venv && python -c 'import sys; assert sys.prefix=="/workspace/.venv"' && pip --version && node -e 'if (process.platform !== "linux") process.exit(1)' && npm --version && git --version && curl --version && printf persisted > /workspace/offline-result`)
	case "offset":
		r, err := c.command(`set -o pipefail; sync marker; /usr/sbin/filefrag -v -b4096 marker | awk '$1 == "0:" && $2 == "0.." { sub(/\.\.$/, "", $4); printf "%.0f\n", $4 * 4096; found = 1 } END { exit !found }'`, 15)
		if err != nil || r.ExitCode != 0 {
			return fmt.Errorf("locating marker: %s %v", r.Stderr, err)
		}
		fmt.Print(r.Stdout)
		return nil
	case "write":
		if err = c.call("read_file", map[string]any{"path": "../etc/passwd"}, nil); err == nil {
			return errors.New("file tool accepted a path outside the workspace")
		}
		if err = c.call("write_file", map[string]any{"path": "marker", "text": id}, nil); err != nil {
			return err
		}
		if err = c.success(`test "$(id -u)" = 1000 && test -z "$(ip route show default)" && grep -Eq '^NoNewPrivs:[[:space:]]+1$' /proc/self/status && git --version >/dev/null && test -z "${BASALT_HOST_CANARY:-}${SSH_AUTH_SOCK:-}${AWS_SECRET_ACCESS_KEY:-}${META_PASSWORD:-}" && test ! -S /var/run/docker.sock && test ! -e /etc/basalt-sandbox/config.json && test "$(curl -sS -o /dev/null -w '%{http_code}' --max-time 10 http://169.254.169.254/)" = 403 && test "$(curl -sS -o /dev/null -w '%{http_code}' --max-time 10 http://10.0.0.1/)" = 403 && .venv/bin/pip -q --disable-pip-version-check install six==1.17.0 && curl -fsSL --retry 2 --retry-all-errors --max-time 20 https://registry.npmjs.org/is-number/-/is-number-7.0.0.tgz -o is-number-7.0.0.tgz && npm --loglevel=error --no-audit --no-fund install ./is-number-7.0.0.tgz && cp marker /home/sandbox/persistent && sync`); err != nil {
			return err
		}
		if r, err := c.command("echo problem >&2; exit 17", 5); err != nil || r.ExitCode != 17 || r.Stderr != "problem\n" {
			return fmt.Errorf("exit status: %+v %v", r, err)
		}
		if r, err := c.command("head -c 100000 /dev/zero | tr '\\0' x", 10); err != nil || !r.Truncated || len(r.Stdout) != rpc.MaxOutput {
			return errors.New("output limit failed")
		}
		if r, err := c.command("(sleep 3; touch stray) & wait", 1); err != nil || !r.TimedOut {
			return fmt.Errorf("timeout: %+v %v", r, err)
		}
		return c.success("sleep 3; test ! -e stray")
	case "read":
		var f struct{ Text string `json:"text"` }
		if err = c.call("read_file", map[string]any{"path": "marker"}, &f); err != nil {
			return err
		}
		if f.Text != id {
			return errors.New("restored task marker differs")
		}
		return c.success(`cmp marker /home/sandbox/persistent && .venv/bin/python -c 'import six; assert six.__version__ == "1.17.0"' && node -e 'if (!require("is-number")(42)) process.exit(1)'`)
	default:
		return errors.New("expected fresh, offline, write, offset or read")
	}
}

func main() {
	if len(os.Args) != 3 || !taskid.Valid(os.Args[2]) {
		fmt.Fprintln(os.Stderr, "workload fresh|offline|write|offset|read TASK_ID")
		os.Exit(2)
	}
	if err := test(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, strings.TrimSpace(err.Error()))
		os.Exit(1)
	}
	if os.Args[1] != "offset" {
		fmt.Println(os.Args[1], "passed", os.Args[2])
	}
}
