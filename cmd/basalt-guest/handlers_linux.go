package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/policy"
	"github.com/hejw/basalt/internal/preview"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
)

const guestView = workspace.Slot("/var/lib/basalt-project/view")

var activePolicy atomic.Pointer[policy.Policy]

func configurePolicy(data []byte, group string) error {
	var cfg rpc.GuestPolicy
	if err := json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	if cfg.Policy == nil || activePolicy.Load() != nil {
		return errors.New("guest policy already configured or empty")
	}
	if err := cfg.Policy.Normalize(); err != nil {
		return err
	}
	if len(cfg.Policy.Secrets) > 0 {
		if len(cfg.CA) == 0 {
			return errors.New("missing egress CA")
		}
		if err := os.MkdirAll(filepath.Dir(policy.GuestCA), 0755); err != nil {
			return err
		}
		if err := policy.WriteTrustBundle(policy.GuestCA, cfg.CA); err != nil {
			return err
		}
	}
	if cfg.Policy.PidsMax > 0 {
		if err := setGuestPids(group, cfg.Policy.PidsMax); err != nil {
			return err
		}
	}
	activePolicy.Store(cfg.Policy)
	return nil
}

func setGuestPids(group string, limit int) error {
	if err := os.WriteFile(filepath.Join(group, "cgroup.subtree_control"), []byte("+pids"), 0600); err != nil {
		return err
	}
	child := filepath.Join(group, "policy-workloads")
	if err := os.MkdirAll(child, 0755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(child, "pids.max"), []byte(strconv.Itoa(limit)), 0600)
}

func (a *guestAgent) guestPreview(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("HEAD /preview", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(preview.ProbeHeader, "1")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/preview/{port}", func(w http.ResponseWriter, r *http.Request) {
		port, err := strconv.Atoi(r.PathValue("port"))
		a.RLock()
		allowed := !a.closing && err == nil && activePolicy.Load().PermitsPreview(port)
		a.RUnlock()
		if !allowed {
			http.Error(w, "preview port denied", http.StatusForbidden)
			return
		}
		host := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		transport := preview.Transport(func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp4", host)
		})
		preview.Forward(w, r, transport, url.URL{Scheme: "http", Host: host}, r.Header.Get(preview.PathHeader), "", "", true)
	})
	mux.Handle("/", next)
	return mux
}

func stageFile(args []string) error {
	if os.Geteuid() != userID {
		return errors.New("stage workspace requires the sandbox user")
	}
	if len(args) == 1 && args[0] == "stage-export" {
		return filetree.Pack(os.Stdout, rpc.Workspace, rpc.StageFormat)
	}
	if len(args) == 3 && args[0] == "stage-import" {
		limit, err := strconv.ParseInt(args[2], 10, 64)
		if err != nil || limit <= 0 {
			return errors.New("invalid stage disk size")
		}
		return filetree.UnpackLimited(os.Stdin, args[1], rpc.StageFormat, limit)
	}
	return errors.New("invalid stage operation")
}

func (a *guestAgent) stageServer() http.Handler {
	handler := rpc.StageHandler{
		Import: func(ctx context.Context, r io.Reader, limit int64) error {
			dir, err := os.MkdirTemp(filepath.Dir(rpc.Workspace), ".stage-")
			if err != nil {
				return err
			}
			defer filetree.RemoveTree(dir)
			if err = os.Chown(dir, userID, userID); err != nil {
				return err
			}
			cmd := userHelperCmd(ctx, "stage-import", dir, strconv.FormatInt(limit, 10))
			cmd.Stdin = r
			if err = cmd.Run(); err != nil {
				var ex *exec.ExitError
				if errors.As(err, &ex) && ex.ExitCode() == 65 {
					return filetree.ErrArchiveLimit
				}
				return err
			}
			return filetree.ExchangeDirs(dir, rpc.Workspace)
		},
		Export: func(ctx context.Context, w io.Writer) error {
			cmd := userHelperCmd(ctx, "stage-export")
			cmd.Stdout = w
			return cmd.Run()
		},
		Run: func(ctx context.Context, s rpc.StageCommand, out, stderr io.Writer) (int, error) {
			result, err := a.runTool(ctx, s, out, stderr)
			if result.TimedOut {
				return 124, err
			}
			return result.ExitCode, err
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.Lock()
		defer a.Unlock()
		if a.closing {
			http.Error(w, "VM stopping", http.StatusServiceUnavailable)
			return
		}
		h := handler
		if r.Method == http.MethodPut {
			limit, err := strconv.ParseInt(r.Header.Get(rpc.StageLimitHeader), 10, 64)
			if err != nil || limit <= 0 {
				http.Error(w, "missing stage disk size", 400)
				return
			}
			h.MaxBytes = limit
		}
		h.ServeHTTP(w, r)
	})
}

func prepareProject() (rpc.Result, error) {
	if err := guestView.Adopt(rpc.Workspace); err != nil {
		return rpc.Result{}, err
	}
	if _, err := guestView.Base(); errors.Is(err, os.ErrNotExist) {
		return rpc.Result{Stdout: "new"}, nil
	} else {
		return rpc.Result{Stdout: "attached"}, err
	}
}

func projectFiles(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		base, err := guestView.Base()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set(rpc.BaseHeader, base)
		cmd := userHelperCmd(r.Context(), "project-export")
		cmd.Stdout = w
		if err = cmd.Run(); err != nil {
			panic(http.ErrAbortHandler)
		}
	case http.MethodPut:
		err := guestView.Replace(r.Header.Get(rpc.BaseHeader), func(dir string) error {
			if err := os.Chown(dir, userID, userID); err != nil {
				return err
			}
			cmd := userHelperCmd(r.Context(), "project-stage", dir)
			cmd.Stdin = r.Body
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("stage guest workspace: %w", err)
			}
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), 500)
		}
	default:
		http.Error(w, "expected GET or PUT", http.StatusMethodNotAllowed)
	}
}

func projectHelper(args []string) error {
	if os.Geteuid() != userID {
		return errors.New("project files require sandbox identity")
	}
	if len(args) == 1 && args[0] == "project-export" {
		return filetree.PackLimited(os.Stdout, rpc.Workspace, workspace.FilesFormat, workspace.Private, filetree.DefaultArchiveBytes)
	}
	if len(args) == 2 && args[0] == "project-stage" {
		return workspace.Stage(os.Stdin, guestView.Work(), args[1])
	}
	return errors.New("invalid workspace file operation")
}
