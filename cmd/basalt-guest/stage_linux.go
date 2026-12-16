package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/rpc"
)

func stageFile(args []string) error {
	if os.Geteuid() != userID {
		return errors.New("stage workspace requires the sandbox user")
	}
	if len(args) == 1 && args[0] == "stage-export" {
		return filetree.Pack(os.Stdout, rpc.Workspace, rpc.StageFormat)
	}
	if len(args) == 3 && args[0] == "stage-import" {
		limit, e := strconv.ParseInt(args[2], 10, 64)
		if e != nil || limit <= 0 {
			return errors.New("invalid stage disk size")
		}
		return filetree.UnpackLimited(os.Stdin, args[1], rpc.StageFormat, limit)
	}
	return errors.New("invalid stage operation")
}

func stageServer(lock *guestGate, group string, image *rpc.GuestImage, proxyAddress string) http.Handler {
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
			cmd := exec.CommandContext(ctx, "/proc/self/exe", "stage-import", dir, strconv.FormatInt(limit, 10))
			asUser(cmd)
			cmd.Stdin = r
			cmd.Stderr = os.Stderr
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
			cmd := exec.CommandContext(ctx, "/proc/self/exe", "stage-export")
			asUser(cmd)
			cmd.Stdout = w
			cmd.Stderr = os.Stderr
			return cmd.Run()
		},
		Run: func(ctx context.Context, s rpc.StageCommand, out, stderr io.Writer) (int, error) {
			result, err := runTool(ctx, s, group, image, proxyAddress, out, stderr)
			if result.TimedOut {
				return 124, err
			}
			return result.ExitCode, err
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		if lock.closing {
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
