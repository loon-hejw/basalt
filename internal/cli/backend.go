package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/policyfile"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
)

const workspaceCommands = "workspace save|sync ID [--revision REV --resolve PATH ...]"
const driverUsage = "basalt sandbox [--driver container|microvm|native] create|run [--image REF | --template NAME] [--storage PROFILE] [--network none|egress] [--policy FILE] [-- COMMAND ...]\nup|down|status|build-template [Sandboxfile] | serve-local [--socket PATH] | mcp [--from Sandboxfile | ID]\nlist | inspect ID | fork [--count N] ID | merge CHILD | start|stop|sync ID | rm [-f] ID | exec ID -- COMMAND | install ID PACKAGE... | put|get | workspace save|sync | doctor\nbasalt sandbox --server HTTPS_URL [--ca FILE] claim|release|fork|merge|ps|logs|preview|pause|resume|checkpoint|checkpoints|rewind|usage"

func sandboxDispatch(ctx context.Context, args []string, opts local.Options, streams driver.JobIO) error {
	if handled, err := remoteSandbox(ctx, args, streams); handled {
		return err
	}
	name := ""
	selected := false
	rest := make([]string, 0, len(args))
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
				i++
				if i >= len(args) {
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
		// Preserve the complete tool argument vector, including flags after the task ID.
		if len(rest) >= 2 && (rest[0] == "exec" || rest[0] == "mcp" || rest[0] == "get" || rest[0] == "put") && !strings.HasPrefix(arg, "-") {
			rest = append(rest, args[i+1:]...)
			break
		}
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
		override := ""
		if selected {
			override = name
		}
		return sandboxUp(ctx, override, opts, rest, streams)
	case "down":
		return sandboxDown(ctx, opts, rest, streams)
	case "status":
		return sandboxStatus(ctx, opts, rest, streams)
	case "build-template":
		return sandboxBuildTemplate(rest, streams)
	case "serve-local":
		override := ""
		if selected {
			override = name
		}
		return sandboxServeLocal(ctx, override, opts, rest, streams)
	case "mcp":
		override := ""
		if selected {
			override = name
		}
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
	// The operator-owned microVM socket is sufficient for tool access.
	if name == driver.MicroVM && runtime.GOOS == "linux" {
		switch op {
		case "workspace":
			return workspaceCLI(ctx, streams, append([]string{op}, rest...), rpc.LocalTool)
		case "exec", "get", "put", "mcp":
			if len(rest) == 0 {
				return errors.New("task ID required")
			}
			call := rpc.LocalTool(rest[0])
			var enabled bool
			if op == "mcp" {
				v, err := call(ctx, rpc.Request{Op: rpc.OpWorkspaceEnabled})
				if err != nil {
					return err
				}
				enabled, err = strconv.ParseBool(v.Stdout)
				if err != nil {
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
		installer, ok := b.(interface {
			Install(context.Context, string, []string) (rpc.Result, error)
		})
		if !ok {
			return errors.New("package installation requires a writable microVM session")
		}
		result, err := installer.Install(ctx, rest[0], rest[1:])
		if err != nil {
			return err
		}
		fmt.Fprint(streams.Stdout, result.Stdout)
		fmt.Fprint(streams.Stderr, result.Stderr)
		if result.TimedOut {
			return exitStatus(124)
		}
		if result.ExitCode != 0 {
			return exitStatus(result.ExitCode)
		}
		return nil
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
	}
	if op == "rm" {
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
	switch op {
	case "exec", "mcp", "get", "put":
		enabled := false
		if op == "mcp" {
			v, e := b.Inspect(ctx, key)
			if e != nil {
				return e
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
		if syncer, ok := b.(interface {
			Sync(context.Context, string) error
		}); ok {
			return syncer.Sync(ctx, key)
		}
		return errors.New("driver uses a persistent disk")

	case "inspect":
		v, e := b.Inspect(ctx, key)
		if e != nil {
			return e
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
	network := fs.String("network", "", "none or egress")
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
	s.Network = driver.NetworkPolicy(*network)
	if s.Network == "public" {
		s.Network = driver.NetEgress
	}
	if *policyPath != "" {
		p, err := policyfile.Load(*policyPath)
		if err != nil {
			return err
		}
		s.Policy = p
	}
	uid, e := operatorUID(name)
	if e != nil {
		return e
	}
	s.Workspace, e = ref.Bind(uid)
	if e != nil {
		return e
	}
	b, err := local.Open(name, opts)
	if err != nil {
		return err
	}
	s.Args = fs.Args()
	if op == "run" {
		s.Mode = driver.ModeJob
		if err := driver.ApplyPolicy(&s); err != nil {
			return err
		}
		if name == driver.Container {
			s.Rootless = true
		}
		code, err := b.RunJob(ctx, s, streams)
		if err != nil {
			return err
		}
		if code != 0 {
			return exitStatus(code)
		}
		return nil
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
	provision := time.Since(created)
	started := time.Now()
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
	image := flags.String("image", "", "original OCI image for cold restore")
	writable := flags.Bool("writable-root", false, "restore the private OCI layer")
	disk := flags.Int("disk", 0, "original hard disk limit in GiB")
	network := flags.String("network", "", "original network mode (none or egress)")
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
	if *network != "" && *network != "none" && *network != "egress" {
		return errors.New("network must be none or egress")
	}
	id := flags.Arg(0)
	b, err := local.Open(name, opts)
	if err != nil {
		return err
	}
	if flags.NFlag() == 0 {
		return b.Start(ctx, id)
	}
	uid, err := operatorUID(name)
	if err != nil {
		return err
	}
	r, err := ref.Bind(uid)
	if err != nil {
		return err
	}
	s := driver.Spec{Driver: name, ID: id, Mode: driver.ModeSession, Image: *image, WritableRoot: *writable, DiskGiB: *disk, Storage: *profile, Workspace: r, Network: driver.NetworkPolicy(*network)}
	if *policyPath != "" {
		s.Policy, err = policyfile.Load(*policyPath)
		if err != nil {
			return err
		}
	}
	given := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	oci := given["image"] || given["writable-root"] || given["disk"]
	if oci && name != driver.Container {
		return errors.New("OCI archive restore requires the container driver")
	}
	current, err := b.Inspect(ctx, id)
	if err == nil {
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
		return b.Start(ctx, id)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if *profile == "" {
		return errors.New("cold restore requires --storage PROFILE")
	}
	if !oci && !given["network"] && !given["policy"] {
		if resume, ok := b.(interface {
			Resume(context.Context, string, string, *workspace.Ref) error
		}); ok {
			return resume.Resume(ctx, id, *profile, r)
		}
	}
	restore, ok := b.(interface {
		Restore(context.Context, driver.Spec) (driver.Instance, error)
	})
	if !ok {
		return errors.New("this driver restores from its instance disk")
	}
	if err = driver.ApplyPolicy(&s); err != nil {
		return err
	}
	_, err = restore.Restore(ctx, s)
	return err
}
