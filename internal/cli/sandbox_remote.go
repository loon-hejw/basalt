package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hejw/basalt/internal/cluster"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
)

type clientConfig struct {
	Server string `json:"server"`
	Token  string `json:"token"`
	CA     string `json:"ca"`
}

func readClientConfig(path string, explicit bool) (clientConfig, error) {
	var cfg clientConfig
	f, err := os.Open(path)
	if !explicit && errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return cfg, err
	}
	if !st.Mode().IsRegular() || st.Size() > 64<<10 {
		return cfg, errors.New("client configuration must be a regular file up to 64 KiB")
	}
	dec := json.NewDecoder(io.LimitReader(f, 64<<10))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&cfg); err != nil {
		return cfg, err
	}
	if dec.Decode(new(any)) != io.EOF {
		return cfg, errors.New("expected one client configuration object")
	}
	if cfg.Token != "" && st.Mode().Perm()&0077 != 0 {
		return cfg, errors.New("client configuration containing a token must be private (0600)")
	}
	return cfg, nil
}

// Only consume connection options before the verb, preserving commands passed to local exec.
func remoteSandbox(ctx context.Context, args []string, streams driver.JobIO) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	first, _, _ := strings.Cut(args[0], "=")
	switch first {
	case "fork", "merge":
		// These verbs also exist locally, where --driver can follow the verb.
		for _, arg := range args[1:] {
			if arg == "--" {
				break
			}
			if arg == "--driver" || strings.HasPrefix(arg, "--driver=") {
				return false, nil
			}
		}
	case "--server", "--ca", "--client-config", "claim", "release", "ps", "logs", "preview", "pause", "resume", "checkpoint", "checkpoints", "rewind", "usage":
	default:
		return false, nil
	}
	fs := flag.NewFlagSet("sandbox", flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	server := fs.String("server", "", "HTTPS controller")
	ca := fs.String("ca", "", "controller CA certificate")
	config := fs.String("client-config", "", "client JSON configuration")
	if err := fs.Parse(args); err != nil {
		return true, err
	}
	path := *config
	if path == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return true, err
		}
		path = filepath.Join(dir, "basalt", "client.json")
	}
	settings, err := readClientConfig(path, *config != "")
	if err != nil {
		return true, err
	}
	for key, dest := range map[string]*string{"BASALT_SERVER": &settings.Server, "BASALT_TOKEN": &settings.Token, "BASALT_CA": &settings.CA} {
		if v := os.Getenv(key); v != "" {
			*dest = v
		}
	}
	if *server != "" {
		settings.Server = *server
	}
	if *ca != "" {
		settings.CA = *ca
	}
	if settings.Server == "" && fs.NFlag() == 0 && (first == "fork" || first == "merge") {
		return false, nil
	}
	client, err := cluster.OpenController(settings.Server, settings.Token, cluster.TLSFiles{CA: settings.CA})
	if err != nil {
		return true, err
	}
	defer client.Close()
	return true, runRemoteSandbox(ctx, client, fs.Args(), streams)
}

func runRemoteSandbox(ctx context.Context, client *cluster.Remote, args []string, streams driver.JobIO) error {
	if len(args) == 0 {
		return errors.New("expected claim, release, fork, merge, ps, logs, preview, pause, resume, checkpoint, checkpoints, rewind or usage")
	}
	op := args[0]
	fs := flag.NewFlagSet(op, flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	var key, project, after, from, until, tenant, cpName, fromCP, forkMode string
	var allowDisk bool
	count, limit := 1, 0
	if op == "claim" || op == "fork" {
		fs.StringVar(&key, "idempotency-key", "", "key to reuse when retrying this request")
	}
	switch op {
	case "claim":
		fs.StringVar(&project, "workspace", "", "workspace name")
	case "fork":
		fs.IntVar(&count, "count", 1, "number of children (1..32)")
		fs.StringVar(&fromCP, "from-checkpoint", "", "checkpoint ID for memory fork")
		fs.StringVar(&forkMode, "mode", "", "fork mode: disk or memory")
	case "checkpoint":
		fs.StringVar(&cpName, "name", "", "optional checkpoint name")
	case "resume":
		fs.BoolVar(&allowDisk, "allow-disk-fallback", false, "allow a cold restart when memory is incompatible")
	case "ps", "logs":
		fs.StringVar(&after, "after", "", "pagination cursor")
	case "usage":
		fs.StringVar(&from, "from", "", "start of UTC window (RFC3339)")
		fs.StringVar(&until, "until", "", "end of UTC window (RFC3339)")
		fs.StringVar(&after, "after", "", "pagination cursor")
		fs.IntVar(&limit, "limit", 0, "maximum items (1..1000)")
		fs.StringVar(&tenant, "tenant", "", "tenant filter")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if (op == "claim" || op == "fork") && key == "" {
		var err error
		key, err = id.New()
		if err != nil {
			return err
		}
		fmt.Fprintln(streams.Stderr, "Idempotency-Key:", key)
	}
	method, path := http.MethodGet, "/sandboxes"
	var body any
	switch op {
	case "ps":
		if fs.NArg() != 0 || after != "" && !id.Valid(after) {
			return errors.New("usage: sandbox ps [--after SANDBOX_ID]")
		}
		if after != "" {
			path += "?after=" + after
		}
	case "usage":
		if fs.NArg() != 0 {
			return errors.New("usage: sandbox usage [--from RFC3339] [--until RFC3339] [--after ID] [--limit N] [--tenant NAME]")
		}
		q := url.Values{}
		if from != "" {
			q.Set("from", from)
		}
		if until != "" {
			q.Set("until", until)
		}
		if after != "" {
			q.Set("after", after)
		}
		if limit > 0 {
			q.Set("limit", strconv.Itoa(limit))
		}
		if tenant != "" {
			q.Set("tenant", tenant)
		}
		path = "/usage"
		if encoded := q.Encode(); encoded != "" {
			path += "?" + encoded
		}
	case "claim":
		if fs.NArg() != 1 {
			return errors.New("usage: sandbox claim [--workspace NAME] TEMPLATE")
		}
		method, path, body = http.MethodPost, "/sandboxclaims", cluster.SandboxClaim{Template: fs.Arg(0), Workspace: project}
	case "release", "fork", "merge", "logs", "preview", "pause", "resume", "checkpoint", "checkpoints", "rewind":
		if !id.Valid(fs.Arg(0)) {
			return fmt.Errorf("%s requires a valid sandbox ID", op)
		}
		path += "/" + fs.Arg(0)
		switch op {
		case "pause", "resume":
			method, path = http.MethodPost, path+"/"+op
			if op == "resume" {
				body = map[string]bool{"allow_disk_fallback": allowDisk}
			}
		case "checkpoint":
			method, path = http.MethodPost, path+"/checkpoints"
			if cpName != "" {
				body = map[string]string{"name": cpName}
			}
		case "checkpoints":
			method, path = http.MethodGet, path+"/checkpoints"
		case "rewind":
			if fs.NArg() != 2 || !id.Valid(fs.Arg(1)) {
				return errors.New("usage: sandbox rewind SANDBOX_ID CHECKPOINT_ID")
			}
			method, path, body = http.MethodPost, path+"/rewind", map[string]string{"checkpoint_id": fs.Arg(1)}
		case "release":
			method, path = http.MethodDelete, "/sandboxclaims/"+fs.Arg(0)
		case "fork":
			if count < 1 || count > 32 {
				return errors.New("fork count must be 1..32")
			}
			payload := map[string]any{"count": count}
			if fromCP != "" {
				payload["from_checkpoint"] = fromCP
			}
			if forkMode != "" {
				payload["mode"] = forkMode
			}
			method, path, body = http.MethodPost, path+"/fork", payload
		case "merge":
			method, path = http.MethodPost, path+"/merge"
		case "logs":
			req := rpc.Request{Op: rpc.OpLogs, Cursor: after}
			if fs.NArg() == 2 {
				if !id.Valid(fs.Arg(1)) || after != "" {
					return errors.New("invalid execution ID or pagination cursor")
				}
				req.Op, req.Path = rpc.OpLog, fs.Arg(1)
			} else if fs.NArg() != 1 {
				return errors.New("usage: sandbox logs [--after CURSOR] SANDBOX_ID [EXECUTION_ID]")
			}
			var result rpc.Result
			if err := client.Request(ctx, http.MethodPost, path+"/call", "", req, &result); err != nil {
				return err
			}
			return json.NewEncoder(streams.Stdout).Encode(json.RawMessage(result.Data))
		case "preview":
			port, err := strconv.Atoi(fs.Arg(1))
			if fs.NArg() != 2 || err != nil || port < 1 || port > 65535 {
				return errors.New("usage: sandbox preview SANDBOX_ID PORT")
			}
			var result struct {
				URL string `json:"url"`
			}
			if err := client.Request(ctx, http.MethodPost, path+"/preview/"+strconv.Itoa(port), "", nil, &result); err != nil {
				return err
			}
			_, err = fmt.Fprintln(streams.Stdout, result.URL)
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("%s requires one sandbox ID", op)
		}
	default:
		return fmt.Errorf("unknown remote sandbox command %q", op)
	}
	var result json.RawMessage
	err := client.Request(ctx, method, path, key, body, &result)
	var api *cluster.ControllerError
	if op == "merge" && errors.As(err, &api) && api.Status == http.StatusConflict {
		var report workspace.Report
		if json.Unmarshal(api.Body, &report) == nil && report.Rejected() {
			if err := json.NewEncoder(streams.Stdout).Encode(report); err != nil {
				return err
			}
			return exitStatus(2)
		}
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(streams.Stdout).Encode(result)
}
