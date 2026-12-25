//go:build darwin || linux

package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/cluster"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/policyfile"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/telemetry"
	"github.com/hejw/basalt/internal/tools"
	"github.com/hejw/basalt/internal/workspace"
	"github.com/spf13/cobra"
)

const (
	workspaceCommands = "workspace save|sync ID [--revision REV --resolve PATH ...]"
	driverUsage       = "basalt sandbox [--driver container|microvm|native] create|run [--image REF | --template NAME] [--storage PROFILE] [--network none|egress] [--policy FILE] [-- COMMAND ...]\nup|down|status|build-template [Sandboxfile] | serve-local [--socket PATH] | mcp [--from Sandboxfile | ID]\nlist | inspect ID | fork [--count N] ID | merge CHILD | start|stop|sync ID | rm [-f] ID | exec ID -- COMMAND | install ID PACKAGE... | put|get | workspace save|sync | doctor\nbasalt sandbox --server HTTPS_URL [--ca FILE] claim|release|fork|merge|ps|logs|preview|pause|resume|checkpoint|checkpoints|rewind|usage"
)

type exitStatus int

func (s exitStatus) Error() string { return fmt.Sprintf("task exited with status %d", s) }

func runClusterRole(ctx context.Context, role, path string) (retErr error) {
	stop, err := telemetry.Open(ctx, role)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, stop()) }()
	if role == "worker" {
		var cfg cluster.WorkerConfig
		if err := cluster.ReadConfig(path, &cfg); err != nil {
			return err
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		return cluster.RunWorker(ctx, cfg, exe)
	}
	var cfg cluster.ServerConfig
	if err := cluster.ReadConfig(path, &cfg); err != nil {
		return err
	}
	dsn := os.Getenv("BASALT_DATABASE_URL")
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	return cluster.RunServer(ctx, cfg, db, dsn)
}

func withSandboxSignals(parent context.Context, run func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx)
	if errors.Is(err, flag.ErrHelp) || (ctx.Err() != nil && errors.Is(err, context.Canceled)) {
		return nil
	}
	return err
}

func addSandboxCommands(root *cobra.Command, stateRoot string) {
	root.AddCommand(&cobra.Command{
		Use: "sandbox [command] [args...]", Short: "Manage sandbox sessions and workspaces", Long: driverUsage, DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
				return cmd.Help()
			}
			return withSandboxSignals(cmd.Context(), func(ctx context.Context) error {
				return sandboxDispatch(ctx, args, backendOptions(stateRoot), driver.JobIO{Stdin: cmd.InOrStdin(), Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr()})
			})
		},
	})
	for _, role := range []string{"server", "worker"} {
		var config string
		service := &cobra.Command{
			Use: role, Short: "Start the cluster " + role, Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if config == "" {
					return fmt.Errorf("%s requires --config FILE", cmd.CommandPath())
				}
				return withSandboxSignals(cmd.Context(), func(ctx context.Context) error { return runClusterRole(ctx, role, config) })
			},
		}
		service.Flags().StringVar(&config, "config", "", "cluster service JSON configuration file")
		root.AddCommand(service)
	}
}

func sandboxDispatch(ctx context.Context, args []string, opts local.Options, streams driver.JobIO) error {
	if handled, err := remoteSandbox(ctx, args, streams); handled {
		return err
	}
	name, selected, rest := "", false, make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		if arg == "--driver" || strings.HasPrefix(arg, "--driver=") {
			if selected {
				return errors.New("specify one driver")
			}
			if arg == "--driver" {
				if i++; i >= len(args) {
					return errors.New("--driver requires a backend")
				}
				name = args[i]
			} else {
				name = strings.TrimPrefix(arg, "--driver=")
			}
			selected = true
			continue
		}
		rest = append(rest, arg)
		if len(rest) >= 2 && (rest[0] == "exec" || rest[0] == "mcp" || rest[0] == "get" || rest[0] == "put") && !strings.HasPrefix(arg, "-") {
			rest = append(rest, args[i+1:]...)
			break
		}
	}
	override := ""
	if selected {
		override = name
	}
	if name == "" {
		name = driver.MicroVM
		if runtime.GOOS == "darwin" {
			name = driver.Native
		}
	}
	if len(rest) == 0 {
		return errors.New(driverUsage)
	}
	op := rest[0]
	if op == "help" || op == "--help" || op == "-h" {
		fmt.Fprintln(streams.Stdout, driverUsage)
		return nil
	}
	if !strings.HasPrefix(op, "-") {
		rest = rest[1:]
	}
	switch op {
	case "up":
		return sandboxUp(ctx, override, opts, rest, streams)
	case "down":
		return sandboxDown(ctx, opts, rest, streams)
	case "status":
		return sandboxStatus(ctx, opts, rest, streams)
	case "build-template":
		return sandboxBuildTemplate(rest, streams)
	case "serve-local":
		return sandboxServeLocal(ctx, override, opts, rest, streams)
	case "mcp":
		if handled, err := sandboxMCPFromFile(ctx, override, opts, rest, streams); handled {
			return err
		}
	case "create", "run":
		return sandboxWorkload(ctx, name, op, rest, opts, streams)
	case "install", "fork", "merge", "list", "doctor", "inspect", "start", "stop", "sync", "rm", "exec", "get", "put", "workspace":
	default:
		if strings.HasPrefix(op, "-") {
			return sandboxWorkload(ctx, name, op, rest, opts, streams)
		}
		return fmt.Errorf("unknown sandbox command %q", op)
	}
	if name == driver.MicroVM && runtime.GOOS == "linux" {
		switch op {
		case "workspace":
			return workspaceCLI(ctx, streams, append([]string{op}, rest...), rpc.LocalTool)
		case "exec", "get", "put", "mcp":
			if len(rest) == 0 {
				return errors.New("task ID required")
			}
			call, enabled := rpc.LocalTool(rest[0]), false
			if op == "mcp" {
				v, err := call(ctx, rpc.Request{Op: rpc.OpWorkspaceEnabled})
				if err != nil {
					return err
				}
				if enabled, err = strconv.ParseBool(v.Stdout); err != nil {
					return err
				}
			}
			return taskTools(ctx, streams, append([]string{op}, rest...), call, enabled, driverUsage)
		}
	}
	if op == "start" {
		return startSandbox(ctx, name, opts, rest, streams)
	}
	b, err := local.Open(name, opts)
	if err != nil {
		return err
	}
	switch op {
	case "install":
		if len(rest) < 2 {
			return errors.New("usage: sandbox install ID PACKAGE...")
		}
		installer, ok := b.(interface{ Install(context.Context, string, []string) (rpc.Result, error) })
		if !ok {
			return errors.New("package installation requires a writable microVM session")
		}
		res, err := installer.Install(ctx, rest[0], rest[1:])
		if err != nil {
			return err
		}
		return emitExecResult(streams, res)
	case "fork", "merge":
		return sandboxBranch(ctx, b, op, rest, streams)
	case "doctor", "list":
		if len(rest) != 0 {
			return errors.New(driverUsage)
		}
		if op == "doctor" {
			if err := b.Doctor(ctx); err != nil {
				return err
			}
			if v, ok := b.(interface{ IsolationMode() string }); ok && v.IsolationMode() != "" {
				fmt.Fprintln(streams.Stdout, v.IsolationMode())
			}
			return nil
		}
		items, err := b.List(ctx)
		if err != nil {
			return err
		}
		return json.NewEncoder(streams.Stdout).Encode(items)
	case "workspace":
		return workspaceCLI(ctx, streams, append([]string{op}, rest...), func(id string) rpc.Handler {
			return func(c context.Context, r rpc.Request) (rpc.Result, error) { return b.Call(c, id, r) }
		})
	case "rm":
		flags := flag.NewFlagSet("rm", flag.ContinueOnError)
		flags.SetOutput(streams.Stderr)
		if len(rest) == 2 && (rest[1] == "-f" || rest[1] == "--force") {
			rest = []string{rest[1], rest[0]}
		}
		var force bool
		flags.BoolVar(&force, "f", false, "force removal")
		flags.BoolVar(&force, "force", false, "force removal")
		if err := flags.Parse(rest); err != nil {
			return err
		}
		if flags.NArg() != 1 {
			return errors.New("rm requires one task ID")
		}
		return b.Remove(ctx, flags.Arg(0), force)
	}
	if len(rest) == 0 {
		return errors.New("task ID required")
	}
	key := rest[0]
	if op == "exec" || op == "mcp" || op == "get" || op == "put" {
		enabled := false
		if op == "mcp" {
			v, err := b.Inspect(ctx, key)
			if err != nil {
				return err
			}
			enabled = v.Spec.Workspace != nil
		}
		return taskTools(ctx, streams, append([]string{op}, rest...), func(c context.Context, r rpc.Request) (rpc.Result, error) { return b.Call(c, key, r) }, enabled, driverUsage)
	}
	if len(rest) != 1 {
		return errors.New(driverUsage)
	}
	switch op {
	case "stop":
		return b.Stop(ctx, key)
	case "sync":
		if syncer, ok := b.(interface{ Sync(context.Context, string) error }); ok {
			return syncer.Sync(ctx, key)
		}
		return errors.New("driver uses a persistent disk")
	case "inspect":
		v, err := b.Inspect(ctx, key)
		if err != nil {
			return err
		}
		return json.NewEncoder(streams.Stdout).Encode(v)
	}
	return errors.New(driverUsage)
}

func sandboxWorkload(ctx context.Context, name, op string, rest []string, opts local.Options, streams driver.JobIO) error {
	fs := flag.NewFlagSet("sandbox", flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	s := driver.Spec{Mode: driver.ModeSession, Driver: name}
	fs.StringVar(&s.CacheProject, "cache-project", "", "project scope for reusable package caches")
	fs.Func("cache-mount", "package cache tool:readonly|locked:lockfile", func(raw string) error {
		m, err := cachemount.Parse(raw)
		if err == nil {
			s.CacheMounts = append(s.CacheMounts, m)
		}
		return err
	})
	fs.BoolVar(&s.WritableRoot, "writable-root", false, "persist a private writable layer over the OCI image")
	fs.BoolVar(&s.AllowPackageInstall, "allow-package-install", false, "authorize guest package management for this microVM")
	fs.StringVar(&s.Image, "image", "", "OCI image reference")
	fs.StringVar(&s.Template, "template", "", "offline runtime source")
	fs.StringVar(&s.Storage, "storage", "", "storage profile")
	fs.Float64Var(&s.CPUs, "cpus", 0, "CPU quota")
	fs.IntVar(&s.MemoryMiB, "memory", 0, "memory quota in MiB")
	fs.IntVar(&s.DiskGiB, "disk", 0, "disk size in GiB")
	fs.StringVar(&s.WorkingDir, "workdir", "", "working directory")
	fs.IntVar(&s.TimeoutSec, "timeout", 0, "command timeout in seconds")
	timings := fs.Bool("timings", false, "write create and start durations as JSON to stderr")
	policyPath := fs.String("policy", "", "versioned JSON or YAML sandbox policy")
	netFlag := fs.String("network", "", "none or egress")
	fs.Func("env", "environment KEY=VALUE", func(v string) error { s.Env = append(s.Env, v); return nil })
	var ref workspace.Ref
	workspaceFlags(fs, &ref)
	if strings.HasPrefix(op, "-") {
		flagName, _, _ := strings.Cut(strings.TrimLeft(op, "-"), "=")
		if op != "--" && fs.Lookup(flagName) == nil {
			return fmt.Errorf("unknown sandbox flag %q", op)
		}
		op = "run"
	}
	if err := fs.Parse(rest); err != nil {
		return err
	}
	s.Network = driver.NetworkPolicy(*netFlag)
	if s.Network == "public" {
		s.Network = driver.NetEgress
	}
	var err error
	if *policyPath != "" {
		if s.Policy, err = policyfile.Load(*policyPath); err != nil {
			return err
		}
	}
	uid, err := operatorUID(name)
	if err != nil {
		return err
	}
	if s.Workspace, err = ref.Bind(uid); err != nil {
		return err
	}
	b, err := local.Open(name, opts)
	if err != nil {
		return err
	}
	s.Args = fs.Args()
	if op == "run" {
		s.Mode, s.Rootless = driver.ModeJob, name == driver.Container
		if err := driver.ApplyPolicy(&s); err != nil {
			return err
		}
		code, err := b.RunJob(ctx, s, streams)
		if err != nil || code == 0 {
			return err
		}
		return exitStatus(code)
	}
	if len(s.Args) > 0 {
		return errors.New("use sandbox run to execute a command")
	}
	if err := driver.ApplyPolicy(&s); err != nil {
		return err
	}
	created := time.Now()
	inst, err := b.Create(ctx, s)
	if err != nil {
		return err
	}
	provision, started := time.Since(created), time.Now()
	if err = b.Start(ctx, inst.ID); err != nil {
		return fmt.Errorf("task %s created, startup failed: %w", inst.ID, err)
	}
	if *timings {
		if err := json.NewEncoder(streams.Stderr).Encode(map[string]float64{"provision_ms": float64(provision.Microseconds()) / 1e3, "start_ms": float64(time.Since(started).Microseconds()) / 1e3}); err != nil {
			return err
		}
	}
	fmt.Fprintln(streams.Stdout, inst.ID)
	return nil
}

func startSandbox(ctx context.Context, name string, opts local.Options, args []string, streams driver.JobIO) error {
	flags := flag.NewFlagSet("start", flag.ContinueOnError)
	flags.SetOutput(streams.Stderr)
	policyPath := flags.String("policy", "", "policy used to create this snapshot")
	profile := flags.String("storage", "", "snapshot storage profile")
	img := flags.String("image", "", "original OCI image for cold restore")
	writable := flags.Bool("writable-root", false, "restore the private OCI layer")
	disk := flags.Int("disk", 0, "original hard disk limit in GiB")
	netFlag := flags.String("network", "", "original network mode (none or egress)")
	var ref workspace.Ref
	workspaceFlags(flags, &ref)
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("start requires one task ID")
	}
	if *netFlag != "" && *netFlag != "none" && *netFlag != "egress" {
		return errors.New("network must be none or egress")
	}
	sid := flags.Arg(0)
	b, err := local.Open(name, opts)
	if err != nil {
		return err
	}
	if flags.NFlag() == 0 {
		return b.Start(ctx, sid)
	}
	uid, err := operatorUID(name)
	if err != nil {
		return err
	}
	r, err := ref.Bind(uid)
	if err != nil {
		return err
	}
	s := driver.Spec{Driver: name, ID: sid, Mode: driver.ModeSession, Image: *img, WritableRoot: *writable, DiskGiB: *disk, Storage: *profile, Workspace: r, Network: driver.NetworkPolicy(*netFlag)}
	if *policyPath != "" {
		if s.Policy, err = policyfile.Load(*policyPath); err != nil {
			return err
		}
	}
	given := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	oci := given["image"] || given["writable-root"] || given["disk"]
	if oci && name != driver.Container {
		return errors.New("OCI archive restore requires the container driver")
	}
	if current, err := b.Inspect(ctx, sid); err == nil {
		stored := current.Spec
		if given["image"] && stored.Image != s.Image || given["writable-root"] && stored.WritableRoot != s.WritableRoot || given["disk"] && stored.DiskGiB != s.DiskGiB || given["network"] && stored.Network != s.Network {
			return errors.New("restore configuration differs from the existing session")
		}
		if *profile != "" && stored.Storage != *profile || r != nil && !reflect.DeepEqual(stored.Workspace, r) {
			return errors.New("restore storage or workspace differs from the existing session")
		}
		if given["policy"] {
			stored.Policy = s.Policy
			if err = driver.ApplyPolicy(&stored); err != nil {
				return err
			}
			if stored.PolicyDigest != current.Spec.PolicyDigest {
				return errors.New("restore policy differs from existing session")
			}
		}
		return b.Start(ctx, sid)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if *profile == "" {
		return errors.New("cold restore requires --storage PROFILE")
	}
	if !oci && !given["network"] && !given["policy"] {
		if resume, ok := b.(interface{ Resume(context.Context, string, string, *workspace.Ref) error }); ok {
			return resume.Resume(ctx, sid, *profile, r)
		}
	}
	restore, ok := b.(interface{ Restore(context.Context, driver.Spec) (driver.Instance, error) })
	if !ok {
		return errors.New("this driver restores from its instance disk")
	}
	if err = driver.ApplyPolicy(&s); err != nil {
		return err
	}
	_, err = restore.Restore(ctx, s)
	return err
}

func sandboxBranch(ctx context.Context, b driver.Backend, op string, args []string, streams driver.JobIO) error {
	branch, ok := b.(driver.Brancher)
	if !ok {
		return fmt.Errorf("%s does not support fork", b.Name())
	}
	if op == "merge" {
		if len(args) != 1 || !taskid.Valid(args[0]) {
			return errors.New("merge requires one child sandbox ID")
		}
		r, err := branch.Merge(ctx, args[0])
		if err != nil {
			return err
		}
		if err = json.NewEncoder(streams.Stdout).Encode(r); err != nil {
			return err
		}
		if r.Rejected() {
			return exitStatus(2)
		}
		return nil
	}
	fs := flag.NewFlagSet("fork", flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	n := fs.Int("count", 1, "number of independent children from this checkpoint (1..32)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || !taskid.Valid(fs.Arg(0)) || *n < 1 || *n > 32 {
		return errors.New("usage: sandbox fork [--count 1..32] PARENT_ID")
	}
	children := make([]string, *n)
	for i := range children {
		var err error
		if children[i], err = taskid.New(); err != nil {
			return err
		}
	}
	if err := branch.Fork(ctx, fs.Arg(0), children); err != nil {
		return fmt.Errorf("fork with child IDs %s: %w", strings.Join(children, ", "), err)
	}
	for _, child := range children {
		if _, err := fmt.Fprintln(streams.Stdout, child); err != nil {
			return err
		}
	}
	return nil
}

func workspaceCLI(ctx context.Context, streams driver.JobIO, args []string, handler func(string) rpc.Handler) error {
	if len(args) < 3 || !taskid.Valid(args[2]) || (args[1] != "save" && args[1] != "sync") {
		return errors.New(workspaceCommands)
	}
	req := rpc.Request{Op: rpc.WorkspaceSync}
	if args[1] == "save" {
		req.Op = rpc.WorkspaceSave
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

func emitExecResult(streams driver.JobIO, res rpc.Result) error {
	if _, err := fmt.Fprint(streams.Stdout, res.Stdout); err != nil {
		return err
	}
	if _, err := fmt.Fprint(streams.Stderr, res.Stderr); err != nil {
		return err
	}
	if res.Truncated {
		fmt.Fprintln(streams.Stderr, "sandbox output truncated")
	}
	if res.TimedOut {
		return exitStatus(124)
	}
	if res.ExitCode != 0 {
		return exitStatus(res.ExitCode)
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
		res, err := call(ctx, req)
		if err != nil {
			return err
		}
		return emitExecResult(streams, res)
	case "mcp":
		if len(args) != 2 {
			return errors.New(help)
		}
		server := tools.Server(call, workspaceEnabled, args[1])
		if caps, err := call(ctx, rpc.Request{Op: rpc.OpProcessCapabilities}); err == nil && caps.Stdout == rpc.ProcessCapability {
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

func putFile(ctx context.Context, call rpc.Handler, localPath, remotePath string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil {
		return err
	} else if !info.Mode().IsRegular() {
		return errors.New("expected a regular input file")
	}
	data, err := safefs.ReadLimited(f, rpc.MaxFile)
	if err != nil {
		return err
	}
	_, err = call(ctx, rpc.Request{Op: rpc.OpWrite, Path: remotePath, Data: data})
	return err
}

func getFile(ctx context.Context, call rpc.Handler, remotePath, localPath string) error {
	r, err := call(ctx, rpc.Request{Op: rpc.OpRead, Path: remotePath})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(localPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(r.Data)
	if err = errors.Join(err, f.Close()); err != nil {
		return errors.Join(err, os.Remove(localPath))
	}
	return nil
}
