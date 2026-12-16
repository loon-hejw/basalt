package cli

import (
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

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/storage"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/local"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/sandboxfile"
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
	sum := sha256.Sum256([]byte(absFile))
	dir := filepath.Join(root, "projects")
	if err := storage.PrivateDirectory(dir); err != nil {
		return "", err
	}
	return filepath.Join(dir, hex.EncodeToString(sum[:8])+".json"), nil
}

func detectHostCapabilities() (hasKVM, hasVZ bool) {
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/dev/kvm"); err == nil {
			hasKVM = true
		}
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		if os.Getenv("BASALT_VM_CONFIG") != "" {
			hasVZ = true
		} else if dir, err := os.UserConfigDir(); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "basalt", "vz.json")); err == nil {
				hasVZ = true
			}
		}
	}
	return hasKVM, hasVZ
}

func ensureProjectSandbox(ctx context.Context, overrideDriver string, opts local.Options, filePath string) (localProjectState, driver.Instance, driver.Backend, error) {
	sf, abs, err := sandboxfile.Load(filePath)
	if err != nil {
		return localProjectState{}, driver.Instance{}, nil, err
	}
	hasKVM, hasVZ := detectHostCapabilities()
	drv := overrideDriver
	if drv == "" {
		drv = sf.ResolveDriver(runtime.GOOS, runtime.GOARCH, hasKVM, hasVZ)
	}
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
		if installer, ok := b.(interface {
			Install(context.Context, string, []string) (rpc.Result, error)
		}); ok {
			if _, err := installer.Install(ctx, inst.ID, sf.Packages); err != nil {
				return localProjectState{}, inst, b, err
			}
		}
	}
	inst, _ = b.Inspect(ctx, inst.ID)
	st = localProjectState{SandboxID: inst.ID, Driver: drv, File: abs, Name: sf.Name}
	if err := storage.WriteJSON(statePath, st, 0700, 0600); err != nil {
		return st, inst, b, err
	}
	return st, inst, b, nil
}

func sandboxUp(ctx context.Context, overrideDriver string, opts local.Options, args []string, streams driver.JobIO) error {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	file := fs.String("file", "", "path to Sandboxfile")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := *file
	if path == "" && fs.NArg() > 0 {
		path = fs.Arg(0)
	}
	_, inst, _, err := ensureProjectSandbox(ctx, overrideDriver, opts, path)
	if err != nil {
		return err
	}
	return json.NewEncoder(streams.Stdout).Encode(inst)
}

func sandboxDown(ctx context.Context, opts local.Options, args []string, streams driver.JobIO) error {
	fs := flag.NewFlagSet("down", flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	file := fs.String("file", "", "path to Sandboxfile")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := *file
	if path == "" && fs.NArg() > 0 {
		path = fs.Arg(0)
	}
	_, abs, err := sandboxfile.Load(path)
	if err != nil {
		return err
	}
	statePath, err := projectStatePath(opts, abs)
	if err != nil {
		return err
	}
	var st localProjectState
	if err := storage.ReadJSON(statePath, &st); err != nil {
		return err
	}
	b, err := local.Open(st.Driver, opts)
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
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	file := fs.String("file", "", "path to Sandboxfile")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := *file
	if path == "" && fs.NArg() > 0 {
		path = fs.Arg(0)
	}
	_, abs, err := sandboxfile.Load(path)
	if err != nil {
		return err
	}
	statePath, err := projectStatePath(opts, abs)
	if err != nil {
		return err
	}
	var st localProjectState
	if err := storage.ReadJSON(statePath, &st); err != nil {
		return err
	}
	b, err := local.Open(st.Driver, opts)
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
	file := fs.String("file", "", "path to Sandboxfile")
	version := fs.String("version", "v1", "template version")
	k8s := fs.Bool("k8s", false, "emit Kubernetes SandboxTemplate YAML")
	ns := fs.String("namespace", "default", "Kubernetes namespace (with --k8s)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := *file
	if path == "" && fs.NArg() > 0 {
		path = fs.Arg(0)
	}
	sf, _, err := sandboxfile.Load(path)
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

// sandboxServeLocal runs a lightweight, zero-DB, zero-TLS HTTP/1.1 v1 bridge
// over a private 0600 Unix domain socket for unified Python/TS SDK local mode.
func sandboxServeLocal(ctx context.Context, driverName string, opts local.Options, args []string, streams driver.JobIO) error {
	fs := flag.NewFlagSet("serve-local", flag.ContinueOnError)
	fs.SetOutput(streams.Stderr)
	sock := fs.String("socket", defaultLocalSocketPath(), "Unix socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if driverName == "" || driverName == "auto" {
		hasKVM, hasVZ := detectHostCapabilities()
		driverName = (&sandboxfile.File{}).ResolveDriver(runtime.GOOS, runtime.GOARCH, hasKVM, hasVZ)
	}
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
	mux := newLocalV1Mux(b)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(stop)
	}()
	fmt.Fprintf(streams.Stderr, "basalt local v1 bridge listening on unix://%s (driver=%s)\n", *sock, driverName)
	err = srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func newLocalV1Mux(b driver.Backend) *http.ServeMux {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(w http.ResponseWriter, code int, err error) {
		reply(w, code, map[string]string{"error": err.Error()})
	}
	mux.HandleFunc("GET /v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		list, err := b.List(r.Context())
		if err != nil {
			fail(w, 500, err)
			return
		}
		reply(w, 200, list)
	})
	mux.HandleFunc("POST /v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		var spec driver.Spec
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&spec); err != nil {
			fail(w, 400, err)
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
		inst, err := b.Inspect(r.Context(), r.PathValue("id"))
		if err != nil {
			fail(w, 404, err)
			return
		}
		reply(w, 200, inst)
	})
	mux.HandleFunc("DELETE /v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		sid := r.PathValue("id")
		if err := b.Remove(r.Context(), sid, true); err != nil {
			fail(w, 400, err)
			return
		}
		reply(w, 202, map[string]string{"id": sid, "state": "deleted"})
	})
	mux.HandleFunc("POST /v1/sandboxes/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		sid := r.PathValue("id")
		if err := b.Start(r.Context(), sid); err != nil {
			fail(w, 409, err)
			return
		}
		inst, _ := b.Inspect(r.Context(), sid)
		reply(w, 202, inst)
	})
	mux.HandleFunc("POST /v1/sandboxes/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		sid := r.PathValue("id")
		if err := b.Stop(r.Context(), sid); err != nil {
			fail(w, 409, err)
			return
		}
		inst, _ := b.Inspect(r.Context(), sid)
		reply(w, 202, inst)
	})
	mux.HandleFunc("POST /v1/sandboxes/{id}/call", func(w http.ResponseWriter, r *http.Request) {
		var req rpc.Request
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
			fail(w, 400, err)
			return
		}
		res, err := b.Call(r.Context(), r.PathValue("id"), req)
		if err != nil {
			fail(w, 400, err)
			return
		}
		reply(w, 200, res)
	})
	mux.HandleFunc("POST /v1/sandboxes/{id}/install", func(w http.ResponseWriter, r *http.Request) {
		installer, ok := b.(interface {
			Install(context.Context, string, []string) (rpc.Result, error)
		})
		if !ok {
			fail(w, 409, errors.New("install unsupported on this local driver"))
			return
		}
		var body struct {
			Packages []string `json:"packages"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
			fail(w, 400, err)
			return
		}
		res, err := installer.Install(r.Context(), r.PathValue("id"), body.Packages)
		if err != nil {
			fail(w, 400, err)
			return
		}
		reply(w, 200, res)
	})
	mux.HandleFunc("POST /v1/sandboxes/{id}/fork", func(w http.ResponseWriter, r *http.Request) {
		brancher, ok := b.(interface {
			Fork(context.Context, string, []string) error
		})
		if !ok {
			fail(w, 409, errors.New("fork unsupported on this local driver"))
			return
		}
		var body struct {
			Count int `json:"count"`
		}
		body.Count = 1
		if r.ContentLength != 0 {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
				fail(w, 400, err)
				return
			}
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
			return
		}
		reply(w, 202, map[string][]string{"children": children})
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
		if strings.HasPrefix(args[i], "--from=") {
			from = strings.TrimPrefix(args[i], "--from=")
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
	call := func(ctx context.Context, req rpc.Request) (rpc.Result, error) {
		return b.Call(ctx, inst.ID, req)
	}
	return true, taskTools(ctx, streams, []string{"mcp", inst.ID}, call, inst.Spec.Workspace != nil, driverUsage)
}
