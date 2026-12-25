package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/router"
	"github.com/spf13/cobra"
)

const sandboxUsage = `Basalt Sandbox — AI Agent Sandbox Platform

Quickstart (local all-in-one with Web Console):
  basalt-sandbox up [--listen 127.0.0.1:8080] [--driver auto|container|microvm|native]
  basalt-sandbox init [--template default|code-interpreter|browser]

Local sessions & declarative projects:
  basalt-sandbox [--driver container|microvm|native] create|run|list|inspect|exec|install|put|get|start|stop|sync|rm|fork|merge|workspace|mcp|doctor
  basalt-sandbox project up|down|status|build-template [Sandboxfile]
  basalt-sandbox serve-local [--socket PATH]

Cluster & RL rollouts:
  basalt-sandbox server --config server.json
  basalt-sandbox worker --config worker.json
  basalt-sandbox router --listen :8080 --cells cells.json
  basalt-sandbox --server HTTPS_URL [--ca FILE] claim|release|ps|logs|preview|pause|resume|checkpoint|checkpoints|rewind|rollout|usage`

var sandboxTemplates = map[string]string{
	"default": `name: my-agent-sandbox
driver: auto
image: python:3.12-slim
network: none
cpus: 2
memory_mib: 1024
disk_gib: 4
`,
	"code-interpreter": `name: code-interpreter
driver: auto
image: python:3.12-slim
network: none
writable_root: true
cpus: 2
memory_mib: 2048
disk_gib: 8
`,
	"browser": `name: browser-agent
driver: auto
image: mcr.microsoft.com/playwright:v1.49.0-noble
network: egress
cpus: 2
memory_mib: 2048
disk_gib: 8
`,
}

const defaultSandboxPolicy = `version: 1
network:
  mode: egress
  allow_domains:
    - pypi.org
    - files.pythonhosted.org
    - registry.npmjs.org
  allow_preview_ports:
    - 8080
    - 9222
    - 6080
`

// NewSandboxRootCommand builds the focused CLI for the Basalt Sandbox product.
func NewSandboxRootCommand(root string) *cobra.Command {
	opts := backendOptions(root)
	cmd := &cobra.Command{
		Use:                "basalt-sandbox",
		Short:              "Basalt Sandbox — AI Agent Sandbox Platform",
		Long:               sandboxUsage,
		SilenceUsage:       true,
		SilenceErrors:      true,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
				return cmd.Help()
			}
			streams := driver.JobIO{Stdin: cmd.InOrStdin(), Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr()}
			return withSandboxSignals(cmd.Context(), func(ctx context.Context) error {
				switch args[0] {
				case "up":
					return sandboxUpAllInOne(ctx, "", opts, args[1:], streams)
				case "init":
					return runSandboxInit(args[1:], streams)
				case "project":
					if len(args) < 2 {
						return fmt.Errorf("usage: basalt-sandbox project up|down|status|build-template [Sandboxfile]")
					}
					return sandboxDispatch(ctx, args[1:], opts, streams)
				case "server", "worker":
					return runClusterServiceArgs(ctx, args[0], args[1:])
				case "router":
					return runRouterArgs(ctx, args[1:])
				default:
					return sandboxDispatch(ctx, args, opts, streams)
				}
			})
		},
	}
	return cmd
}

func runSandboxInit(args []string, streams driver.JobIO) error {
	tmpl, dir, force := "default", ".", false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			fmt.Fprintln(streams.Stdout, "usage: basalt-sandbox init [--template default|code-interpreter|browser] [--dir DIR] [--force]")
			return nil
		case "--template":
			if i++; i >= len(args) {
				return fmt.Errorf("--template requires a value")
			}
			tmpl = args[i]
		case "--dir":
			if i++; i >= len(args) {
				return fmt.Errorf("--dir requires a value")
			}
			dir = args[i]
		case "--force":
			force = true
		default:
			return fmt.Errorf("unknown flag %q", args[i])
		}
	}
	sfBody, ok := sandboxTemplates[tmpl]
	if !ok {
		return fmt.Errorf("unknown template %q (expected default, code-interpreter, or browser)", tmpl)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	writeOne := func(name, content string) error {
		p := filepath.Join(dir, name)
		if !force {
			if _, err := os.Stat(p); err == nil {
				return fmt.Errorf("%s already exists (use --force to overwrite)", p)
			}
		}
		return os.WriteFile(p, []byte(content), 0644)
	}
	if err := writeOne("Sandboxfile", sfBody); err != nil {
		return err
	}
	if err := writeOne("policy.yaml", defaultSandboxPolicy); err != nil {
		return err
	}
	fmt.Fprintf(streams.Stdout, "Initialized Basalt Sandbox project (%s) in %s\n  - Sandboxfile\n  - policy.yaml\nNext:\n  basalt-sandbox up\n  basalt-sandbox project up\n", tmpl, dir)
	return nil
}

func runClusterServiceArgs(ctx context.Context, role string, args []string) error {
	var config string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			fmt.Printf("usage: basalt-sandbox %s --config FILE\n", role)
			return nil
		case "--config":
			if i++; i >= len(args) {
				return fmt.Errorf("%s --config requires FILE", role)
			}
			config = args[i]
		default:
			return fmt.Errorf("unknown flag %q for %s", args[i], role)
		}
	}
	if config == "" {
		return fmt.Errorf("%s requires --config FILE", role)
	}
	return runClusterRole(ctx, role, config)
}

func runRouterArgs(ctx context.Context, args []string) error {
	listen, cells := ":8080", ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			fmt.Println("usage: basalt-sandbox router [--listen :8080] [--cells cells.json]")
			return nil
		case "--listen":
			if i++; i >= len(args) {
				return fmt.Errorf("--listen requires an address")
			}
			listen = args[i]
		case "--cells":
			if i++; i >= len(args) {
				return fmt.Errorf("--cells requires a file path")
			}
			cells = args[i]
		default:
			return fmt.Errorf("unknown flag %q for router", args[i])
		}
	}
	return router.Run(ctx, listen, cells)
}
