package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/console"
	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/sandboxfile"
	"github.com/hejw/basalt/internal/tools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type localProjectState struct {
	SandboxID string `json:"sandbox_id"`
	Driver    string `json:"driver"`
	File      string `json:"file"`
	Name      string `json:"name"`
}

func projectStatePath(opts local.Options, absFile string) (string, error) {
	root, err := opts.Root()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, "projects")
	if err := storage.PrivateDirectory(dir); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(absFile))
	return filepath.Join(dir, hex.EncodeToString(sum[:8])+".json"), nil
}

func detectHostCapabilities() (hasKVM, hasVZ bool) {
	if runtime.GOOS == "linux" {
		_, err := os.Stat("/dev/kvm")
		hasKVM = err == nil
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		if os.Getenv("BASALT_VM_CONFIG") != "" {
			hasVZ = true
		} else if dir, err := os.UserConfigDir(); err == nil {
			_, err := os.Stat(filepath.Join(dir, "basalt", "vz.json"))
			hasVZ = err == nil
		}
	}
	return hasKVM, hasVZ
}

func parseFileFlag(name string, args []string, streams driver.JobIO) (string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	file := fs.String("file", "", "path to Sandboxfile")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	return cmp.Or(*file, fs.Arg(0)), nil
}

func loadProjectBackend(opts local.Options, filePath string) (localProjectState, string, driver.Backend, error) {
	_, abs, err := sandboxfile.Load(filePath)
	if err != nil {
		return localProjectState{}, "", nil, err
	}
	statePath, err := projectStatePath(opts, abs)
	if err != nil {
		return localProjectState{}, "", nil, err
	}
	var st localProjectState
	if err := storage.ReadJSON(statePath, &st); err != nil {
		return localProjectState{}, "", nil, err
	}
	b, err := local.Open(st.Driver, opts)
	return st, statePath, b, err
}

func ensureProjectSandbox(ctx context.Context, overrideDriver string, opts local.Options, filePath string) (localProjectState, driver.Instance, driver.Backend, error) {
	sf, abs, err := sandboxfile.Load(filePath)
	if err != nil {
		return localProjectState{}, driver.Instance{}, nil, err
	}
	hasKVM, hasVZ := detectHostCapabilities()
	drv := cmp.Or(overrideDriver, sf.ResolveDriver(runtime.GOOS, runtime.GOARCH, hasKVM, hasVZ))
	statePath, err := projectStatePath(opts, abs)
	if err != nil {
		return localProjectState{}, driver.Instance{}, nil, err
	}
	b, err := local.Open(drv, opts)
	if err != nil {
		return localProjectState{}, driver.Instance{}, nil, err
	}
	var st localProjectState
	if err := storage.ReadJSON(statePath, &st); err == nil && id.Valid(st.SandboxID) && st.Driver == drv {
		if inst, err := b.Inspect(ctx, st.SandboxID); err == nil {
			if inst.State != taskstate.Running {
				if err := b.Start(ctx, inst.ID); err != nil {
					return st, inst, b, err
				}
				inst, _ = b.Inspect(ctx, inst.ID)
			}
			return st, inst, b, nil
		}
	}
	spec, err := sf.ToDriverSpec(drv)
	if err != nil {
		return localProjectState{}, driver.Instance{}, nil, err
	}
	inst, err := b.Create(ctx, spec)
	if err != nil {
		return localProjectState{}, driver.Instance{}, nil, err
	}
	if err := b.Start(ctx, inst.ID); err != nil {
		_ = b.Remove(context.WithoutCancel(ctx), inst.ID, true)
		return localProjectState{}, driver.Instance{}, nil, err
	}
	if len(sf.Packages) > 0 {
		if installer, ok := b.(interface{ Install(context.Context, string, []string) (rpc.Result, error) }); ok {
			if _, err := installer.Install(ctx, inst.ID, sf.Packages); err != nil {
				return localProjectState{}, inst, b, err
			}
		}
	}
	inst, _ = b.Inspect(ctx, inst.ID)
	st = localProjectState{SandboxID: inst.ID, Driver: drv, File: abs, Name: sf.Name}
	return st, inst, b, storage.WriteJSON(statePath, st, 0700, 0600)
}

func sandboxUp(ctx context.Context, overrideDriver string, opts local.Options, args []string, streams driver.JobIO) error {
	path, err := parseFileFlag("up", args, streams)
	if err != nil {
		return err
	}
	_, inst, _, err := ensureProjectSandbox(ctx, overrideDriver, opts, path)
	if err != nil {
		return err
	}
	return json.NewEncoder(streams.Stdout).Encode(inst)
}

func sandboxDown(ctx context.Context, opts local.Options, args []string, streams driver.JobIO) error {
	path, err := parseFileFlag("down", args, streams)
	if err != nil {
		return err
	}
	st, statePath, b, err := loadProjectBackend(opts, path)
	if err != nil {
		return err
	}
	if err := b.Remove(ctx, st.SandboxID, true); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = os.Remove(statePath)
	return json.NewEncoder(streams.Stdout).Encode(map[string]string{"removed": st.SandboxID})
}

func sandboxStatus(ctx context.Context, opts local.Options, args []string, streams driver.JobIO) error {
	path, err := parseFileFlag("status", args, streams)
	if err != nil {
		return err
	}
	st, _, b, err := loadProjectBackend(opts, path)
	if err != nil {
		return err
	}
	inst, err := b.Inspect(ctx, st.SandboxID)
	if err != nil {
		return err
	}
	return json.NewEncoder(streams.Stdout).Encode(inst)
}

func sandboxBuildTemplate(args []string, streams driver.JobIO) error {
	fs := flag.NewFlagSet("build-template", flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	file, version, k8s, ns := fs.String("file", "", "path to Sandboxfile"), fs.String("version", "v1", "template version"), fs.Bool("k8s", false, "emit Kubernetes SandboxTemplate YAML"), fs.String("namespace", "default", "Kubernetes namespace (with --k8s)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	sf, _, err := sandboxfile.Load(cmp.Or(*file, fs.Arg(0)))
	if err != nil {
		return err
	}
	var out []byte
	if *k8s {
		out, err = sf.ToK8sTemplateYAML(*ns, *version)
	} else {
		out, err = sf.ToTemplateJSON(*version)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(streams.Stdout, string(out))
	return err
}

func defaultLocalSocketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" && filepath.IsAbs(dir) {
		return filepath.Join(dir, "basalt-local.sock")
	}
	return filepath.Join("/tmp", "basalt-local-"+strconv.Itoa(os.Getuid())+".sock")
}

func resolveLocalDriver(driverName string) string {
	if driverName == "" || driverName == "auto" {
		hasKVM, hasVZ := detectHostCapabilities()
		return (&sandboxfile.File{}).ResolveDriver(runtime.GOOS, runtime.GOARCH, hasKVM, hasVZ)
	}
	return driverName
}

func sandboxUpAllInOne(ctx context.Context, driverName string, opts local.Options, args []string, streams driver.JobIO) error {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	listen := fs.String("listen", "127.0.0.1:8080", "HTTP listen address for API and Web Console")
	sock := fs.String("socket", defaultLocalSocketPath(), "Unix socket path for local SDK access")
	drvFlag := fs.String("driver", cmp.Or(driverName, "auto"), "sandbox driver (auto, container, microvm, native)")
	noUI := fs.Bool("no-ui", false, "disable the embedded Web Console")
	if err := fs.Parse(args); err != nil {
		return err
	}
	resolved := resolveLocalDriver(*drvFlag)
	b, err := local.Open(resolved, opts)
	if err != nil {
		return err
	}
	_ = os.Remove(*sock)
	if err := os.MkdirAll(filepath.Dir(*sock), 0700); err != nil {
		return err
	}
	unixLn, err := net.Listen("unix", *sock)
	if err != nil {
		return err
	}
	defer func() { unixLn.Close(); _ = os.Remove(*sock) }()
	if err := os.Chmod(*sock, 0600); err != nil {
		return err
	}
	tcpLn, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	defer tcpLn.Close()

	httpURL := "http://" + tcpLn.Addr().String()
	meta := console.Meta{
		Mode:         "local",
		Version:      "0.2.0",
		Driver:       resolved,
		Socket:       *sock,
		HTTPAddr:     httpURL,
		AuthRequired: false,
		Capabilities: []string{"sandboxes", "exec", "files", "fork", "mcp"},
	}
	srv := &http.Server{Handler: newLocalV1Mux(b, meta, !*noUI), ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 2)
	go func() { errCh <- srv.Serve(unixLn) }()
	go func() { errCh <- srv.Serve(tcpLn) }()
	go func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(stop)
	}()

	fmt.Fprintf(streams.Stderr, "Basalt Sandbox (local mode) ready\n")
	if !*noUI {
		fmt.Fprintf(streams.Stderr, "  Web Console : %s/console/\n", httpURL)
	}
	fmt.Fprintf(streams.Stderr, "  HTTP API    : %s/v1\n", httpURL)
	fmt.Fprintf(streams.Stderr, "  Unix Socket : unix://%s\n", *sock)
	fmt.Fprintf(streams.Stderr, "  Driver      : %s\n", resolved)

	err = <-errCh
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func sandboxServeLocal(ctx context.Context, driverName string, opts local.Options, args []string, streams driver.JobIO) error {
	fs := flag.NewFlagSet("serve-local", flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	sock := fs.String("socket", defaultLocalSocketPath(), "Unix socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	driverName = resolveLocalDriver(driverName)
	b, err := local.Open(driverName, opts)
	if err != nil {
		return err
	}
	_ = os.Remove(*sock)
	if err := os.MkdirAll(filepath.Dir(*sock), 0700); err != nil {
		return err
	}
	l, err := net.Listen("unix", *sock)
	if err != nil {
		return err
	}
	defer func() { l.Close(); _ = os.Remove(*sock) }()
	if err := os.Chmod(*sock, 0600); err != nil {
		return err
	}
	meta := console.Meta{Mode: "local", Version: "0.2.0", Driver: driverName, Socket: *sock, AuthRequired: false}
	srv := &http.Server{Handler: newLocalV1Mux(b, meta, false), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(stop)
	}()
	fmt.Fprintf(streams.Stderr, "basalt local v1 bridge listening on unix://%s (driver=%s)\n", *sock, driverName)
	if err = srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func newLocalV1Mux(b driver.Backend, meta console.Meta, serveUI bool) *http.ServeMux {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(w http.ResponseWriter, code int, err error) { reply(w, code, map[string]string{"error": err.Error()}) }
	decode := func(w http.ResponseWriter, r *http.Request, max int64, dst any) bool {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, max)).Decode(dst); err != nil {
			fail(w, 400, err)
			return false
		}
		return true
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	console.Register(mux, meta, serveUI)
	mux.HandleFunc("GET /v1/nodes", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, []map[string]any{{
			"id":        "local",
			"arch":      runtime.GOARCH,
			"drivers":   []string{cmp.Or(meta.Driver, "auto")},
			"last_seen": time.Now().UTC().Format(time.RFC3339),
		}})
	})
	mux.HandleFunc("GET /v1/usage", func(w http.ResponseWriter, _ *http.Request) {
		now := time.Now().UTC().Format(time.RFC3339)
		reply(w, 200, map[string]any{"tenant": "local", "owner": "local", "from": now, "until": now, "items": []any{}})
	})
	serveLocalMCP := func(w http.ResponseWriter, r *http.Request) {
		sid := r.PathValue("id")
		inst, err := b.Inspect(r.Context(), sid)
		if err != nil {
			fail(w, 404, err)
			return
		}
		mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
			return tools.Server(func(ctx context.Context, req rpc.Request) (rpc.Result, error) {
				return b.Call(ctx, sid, req)
			}, inst.Spec.Workspace != nil, sid)
		}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: rpc.MaxMessage}).ServeHTTP(w, r)
	}
	mux.HandleFunc("POST /v1/sandboxes/{id}/mcp", serveLocalMCP)
	mux.HandleFunc("DELETE /v1/sandboxes/{id}/mcp", serveLocalMCP)
	mux.HandleFunc("GET /v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		if list, err := b.List(r.Context()); err != nil {
			fail(w, 500, err)
		} else {
			reply(w, 200, list)
		}
	})
	mux.HandleFunc("POST /v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		var spec driver.Spec
		if !decode(w, r, 1<<20, &spec) {
			return
		}
		inst, err := b.Create(r.Context(), spec)
		if err != nil {
			fail(w, 400, err)
			return
		}
		if err := b.Start(r.Context(), inst.ID); err != nil {
			_ = b.Remove(context.WithoutCancel(r.Context()), inst.ID, true)
			fail(w, 500, err)
			return
		}
		inst, _ = b.Inspect(r.Context(), inst.ID)
		reply(w, 202, inst)
	})
	mux.HandleFunc("GET /v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		if inst, err := b.Inspect(r.Context(), r.PathValue("id")); err != nil {
			fail(w, 404, err)
		} else {
			reply(w, 200, inst)
		}
	})
	mux.HandleFunc("DELETE /v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		sid := r.PathValue("id")
		if err := b.Remove(r.Context(), sid, true); err != nil {
			fail(w, 400, err)
		} else {
			reply(w, 202, map[string]string{"id": sid, "state": "deleted"})
		}
	})
	for action, fn := range map[string]func(context.Context, string) error{
		"start": func(ctx context.Context, sid string) error { return b.Start(ctx, sid) },
		"stop":  func(ctx context.Context, sid string) error { return b.Stop(ctx, sid) },
	} {
		mux.HandleFunc("POST /v1/sandboxes/{id}/"+action, func(w http.ResponseWriter, r *http.Request) {
			sid := r.PathValue("id")
			if err := fn(r.Context(), sid); err != nil {
				fail(w, 409, err)
				return
			}
			inst, _ := b.Inspect(r.Context(), sid)
			reply(w, 202, inst)
		})
	}
	mux.HandleFunc("POST /v1/sandboxes/{id}/call", func(w http.ResponseWriter, r *http.Request) {
		var req rpc.Request
		if !decode(w, r, 4<<20, &req) {
			return
		}
		if res, err := b.Call(r.Context(), r.PathValue("id"), req); err != nil {
			fail(w, 400, err)
		} else {
			reply(w, 200, res)
		}
	})
	mux.HandleFunc("POST /v1/sandboxes/{id}/install", func(w http.ResponseWriter, r *http.Request) {
		installer, ok := b.(interface{ Install(context.Context, string, []string) (rpc.Result, error) })
		if !ok {
			fail(w, 409, errors.New("install unsupported on this local driver"))
			return
		}
		var body struct{ Packages []string `json:"packages"` }
		if !decode(w, r, 64<<10, &body) {
			return
		}
		if res, err := installer.Install(r.Context(), r.PathValue("id"), body.Packages); err != nil {
			fail(w, 400, err)
		} else {
			reply(w, 200, res)
		}
	})
	mux.HandleFunc("POST /v1/sandboxes/{id}/fork", func(w http.ResponseWriter, r *http.Request) {
		brancher, ok := b.(interface{ Fork(context.Context, string, []string) error })
		if !ok {
			fail(w, 409, errors.New("fork unsupported on this local driver"))
			return
		}
		body := struct{ Count int `json:"count"` }{Count: 1}
		if r.ContentLength != 0 && !decode(w, r, 4096, &body) {
			return
		}
		if body.Count < 1 || body.Count > 32 {
			fail(w, 400, errors.New("fork count must be 1..32"))
			return
		}
		children := make([]string, body.Count)
		for i := range children {
			cid, err := id.New()
			if err != nil {
				fail(w, 500, err)
				return
			}
			children[i] = cid
		}
		if err := brancher.Fork(r.Context(), r.PathValue("id"), children); err != nil {
			fail(w, 409, err)
		} else {
			reply(w, 202, map[string][]string{"children": children})
		}
	})
	return mux
}

func sandboxMCPFromFile(ctx context.Context, overrideDriver string, opts local.Options, args []string, streams driver.JobIO) (bool, error) {
	from := ""
	for i := 0; i < len(args); i++ {
		if args[i] == "--from" && i+1 < len(args) {
			from = args[i+1]
			break
		}
		if v, ok := strings.CutPrefix(args[i], "--from="); ok {
			from = v
			break
		}
	}
	if from == "" {
		return false, nil
	}
	_, inst, b, err := ensureProjectSandbox(ctx, overrideDriver, opts, from)
	if err != nil {
		return true, err
	}
	return true, taskTools(ctx, streams, []string{"mcp", inst.ID}, func(ctx context.Context, req rpc.Request) (rpc.Result, error) {
		return b.Call(ctx, inst.ID, req)
	}, inst.Spec.Workspace != nil, driverUsage)
}
