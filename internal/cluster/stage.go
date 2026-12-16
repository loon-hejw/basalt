package cluster

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/rpc"
)

// A terminal result may be lost after exec. Persist the claim before forwarding
// the command so a client reconnect or controller restart never replays it.
func (s *server) stage(w http.ResponseWriter, r *http.Request, p Principal) error {
	if r.Method != http.MethodGet && r.Method != http.MethodPut && r.Method != http.MethodPost && r.Method != http.MethodOptions {
		return problem(405, "expected GET, PUT or POST")
	}
	ctx := r.Context()
	id := r.PathValue("id")
	if _, err := s.store.owned(ctx, p, id); err != nil {
		return err
	}
	release, ok := s.locks.Enter(ctx, id, true)
	if !ok {
		return ctx.Err()
	}
	defer release()
	t, err := s.store.owned(ctx, p, id)
	if err != nil {
		return err
	}
	if t.Spec.Kind != "stage" || t.Spec.Workspace != "" || t.Deleting || t.State != taskstate.Running {
		return conflict(t.State)
	}
	if err := safefs.WorkspaceTarget(t.Spec.WorkingDir); err != nil {
		return problem(400, err.Error())
	}
	if err = s.availability(ctx, &t); err != nil {
		return err
	}
	if t.State == taskstate.Unknown {
		return problem(503, "worker unavailable")
	}
	// The authenticated task assignment supplies the content-store namespace.
	// Replacing the external header here also covers old full-transfer clients.
	scope := sha256.Sum256([]byte(t.Tenant + "\x00" + t.Owner + "\x00" + t.Spec.Workspace))
	r.Header.Set(rpc.StageScopeHeader, fmt.Sprintf("%x", scope))
	if r.Header.Get(rpc.StageSyncHeader) != "" && r.Method != http.MethodOptions && r.Method != http.MethodPut {
		return problem(400, "invalid stage sync method")
	}
	if r.Method == http.MethodOptions {
		r.Header.Set(rpc.StageLimitHeader, strconv.FormatInt(int64(t.Spec.Disk)<<30, 10))
	}
	if r.Method == http.MethodPut {
		limit := int64(t.Spec.Disk) << 30
		if r.ContentLength > limit {
			return problem(413, "workspace exceeds disk allowance")
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		r.Header.Set(rpc.StageLimitHeader, strconv.FormatInt(limit, 10))
	}
	if r.Method == http.MethodPost {
		if err := p.cachePermission(t.Spec); err != nil {
			return err
		}
		cmd, err := rpc.ReadStageCommand(w, r)
		if err != nil || !slices.Equal(cmd.Args, t.Spec.Args) || cmd.Timeout != t.Spec.Timeout || cmd.WorkingDir != t.Spec.WorkingDir {
			return problem(400, "command differs from the admitted pipeline stage")
		}
		body, contentType, err := cmd.RequestBody()
		if err != nil {
			return err
		}
		r.Body = struct {
			io.Reader
			io.Closer
		}{body, r.Body}
		r.Header.Set("Content-Type", contentType)
		if err = s.store.claimStage(ctx, id); err != nil {
			return err
		}
	} else if err = s.store.touch(ctx, id, false); err != nil {
		return err
	}
	defer func() {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.store.touch(finish, id, false); err != nil {
			log.Printf("stage %s: update last activity: %v", id, err)
		}
	}()
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	client := rpc.StageClient{HTTP: s.clients[t.Node], URL: s.cfg.Workers[t.Node] + "/internal/stage/" + t.Spec.backend() + "/" + t.ID}
	client.Forward(w, r)
	return nil
}
