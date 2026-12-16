package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"

	"github.com/hejw/basalt/internal/core/filetree"
	"github.com/hejw/basalt/internal/rpc"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sync/semaphore"
)

type remoteForkView struct {
	url    string
	client *http.Client
	budget map[string]filetree.ArchiveUsage
}

func (v remoteForkView) fetch(ctx context.Context, part string, f *os.File) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.url+part, nil)
	if err != nil {
		return "", err
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return "", problem(http.StatusConflict, "worker workspace unavailable for fork export")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fork export: worker HTTP %d", resp.StatusCode)
	}
	cap := filetree.DefaultArchiveBytes
	reserved, measured := v.budget[part]
	if measured {
		cap = reserved.Bytes
	}
	if err = filetree.CopyLimited(f, resp.Body, cap); err != nil {
		if measured && errors.Is(err, filetree.ErrArchiveLimit) {
			return "", errForkChanged
		}
		return "", err
	}
	if measured {
		var actual filetree.ArchiveUsage
		if _, err = f.Seek(0, 0); err == nil {
			actual, err = filetree.MeasureArchive(f)
		}
		if err == nil && (actual.Bytes > reserved.Bytes || actual.Paths > reserved.Paths) {
			return "", errForkChanged
		}
	}
	return resp.Header.Get(rpc.BaseHeader), err
}
func (v remoteForkView) Export(ctx context.Context, f *os.File) (string, error) {
	return v.fetch(ctx, "workspace", f)
}
func (v remoteForkView) Install(ctx context.Context, f *os.File, rev string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, v.url+"workspace", struct{ io.Reader }{f})
	if err != nil {
		return err
	}
	req.Header.Set(rpc.BaseHeader, rev)
	resp, err := v.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return problem(http.StatusConflict, "worker workspace unavailable for merge")
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fork import: worker HTTP %d", resp.StatusCode)
	}
	return nil
}

const forkCapacity = 8 * filetree.DefaultArchiveBytes

var forkScratch = semaphore.NewWeighted(forkCapacity)
var errForkChanged = errors.New("fork workspace grew after sizing")

func (v remoteForkView) measure(ctx context.Context, part string) (filetree.ArchiveUsage, bool, error) {
	var u filetree.ArchiveUsage
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, v.url+part, nil)
	if err != nil {
		return u, false, err
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return u, false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusConflict:
		return u, false, problem(http.StatusConflict, "worker workspace unavailable for fork sizing")
	case 404, 405, 501:
		return u, false, nil // Workers preceding size negotiation.
	case 200:
	default:
		return u, false, fmt.Errorf("size fork snapshot: %s", resp.Status)
	}
	if resp.Header.Get("X-Basalt-Fork-Bytes") == "" {
		return u, false, nil
	}
	u.Bytes, err = strconv.ParseInt(resp.Header.Get("X-Basalt-Fork-Bytes"), 10, 64)
	if err != nil || u.Bytes <= 0 || u.Bytes > filetree.DefaultArchiveBytes {
		return u, false, filetree.ErrArchiveLimit
	}
	u.Paths, err = strconv.ParseInt(resp.Header.Get("X-Basalt-Fork-Paths"), 10, 64)
	if err != nil || u.Paths < 0 || u.Paths > filetree.MaxArchiveEntries {
		return u, false, filetree.ErrArchiveLimit
	}
	v.budget[part] = u
	return u, true, nil
}

func mergeScratch(ctx context.Context, c, p remoteForkView) (int64, error) {
	var sizes []filetree.ArchiveUsage
	for _, part := range []struct {
		v    remoteForkView
		part string
	}{{c, "base"}, {c, "workspace"}, {p, "workspace"}} {
		u, ok, err := part.v.measure(ctx, part.part)
		if err != nil {
			return 0, err
		}
		if !ok {
			clear(c.budget)
			clear(p.budget)
			return forkCapacity, nil
		}
		sizes = append(sizes, u)
	}
	tree := func(u filetree.ArchiveUsage) int64 { return u.Bytes + 8192*u.Paths }
	base, child, parent := sizes[0], sizes[1], sizes[2]
	// Materialization hardlinks regular files. Allow for new directories and
	// links, plus a full output archive while the two source trees are live.
	return (1 << 20) + max(base.Bytes+tree(base), child.Bytes+tree(child), tree(child)+parent.Bytes+tree(parent),
		tree(child)+tree(parent)+8192*(child.Paths+parent.Paths)+filetree.DefaultArchiveBytes), nil
}

func (s *server) mergeRemote(ctx context.Context, w http.ResponseWriter, parent, child Task) error {
	view := func(t Task) remoteForkView {
		return remoteForkView{url: s.cfg.Workers[t.Node] + "/internal/fork-files/" + t.Spec.backend() + "/" + t.ID + "/", client: s.clients[t.Node], budget: map[string]filetree.ArchiveUsage{}}
	}
	for attempt := 0; attempt < 2; attempt++ {
		c, p := view(child), view(parent)
		scratch, err := mergeScratch(ctx, c, p)
		if err != nil {
			return err
		}
		if err = forkScratch.Acquire(ctx, scratch); err != nil {
			return err
		}
		err = func() error {
			defer forkScratch.Release(scratch)
			return transferMerge(ctx, w, c, p)
		}()
		if !errors.Is(err, errForkChanged) {
			return err
		}
	}
	return errForkChanged
}

func transferMerge(ctx context.Context, w http.ResponseWriter, c, p remoteForkView) error {
	base, err := os.CreateTemp("", "basalt-merge-base-")
	if err != nil {
		return err
	}
	if err = os.Remove(base.Name()); err != nil {
		return errors.Join(err, base.Close())
	}
	if _, err = c.fetch(ctx, "base", base); err != nil {
		return errors.Join(err, base.Close())
	}
	if _, err = base.Seek(0, 0); err != nil {
		return errors.Join(err, base.Close())
	}
	report, err := workspace.MergeFork(ctx, base, c, p)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if report.Rejected() {
		status = http.StatusConflict
	}
	jsonReply(w, status, report)
	return nil
}

// Only mTLS-authenticated controller requests reach this transport. The
// controller holds both task gates throughout the three-way merge.
func serveForkFiles(w http.ResponseWriter, r *http.Request, view workspace.View, baseFile string) {
	switch r.PathValue("part") {
	case "base":
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || baseFile == "" {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(baseFile)
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		defer f.Close()
		if r.Method == http.MethodHead {
			forkSizeReply(w, f)
			return
		}
		if err = filetree.CopyLimited(w, f, filetree.DefaultArchiveBytes); err != nil {
			panic(http.ErrAbortHandler)
		}
	case "workspace":
		f, err := os.CreateTemp("", "basalt-fork-files-")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer os.Remove(f.Name())
		defer f.Close()
		switch r.Method {
		case http.MethodHead, http.MethodGet:
			var base string
			base, err = view.Export(r.Context(), f)
			w.Header().Set(rpc.BaseHeader, base)
			if err == nil {
				_, err = f.Seek(0, 0)
			}
			if err == nil && r.Method == http.MethodHead {
				forkSizeReply(w, f)
				return
			}
			if err == nil {
				if err = filetree.CopyLimited(w, f, filetree.DefaultArchiveBytes); err != nil {
					panic(http.ErrAbortHandler)
				}
			}
		case http.MethodPut:
			err = filetree.CopyLimited(f, r.Body, filetree.DefaultArchiveBytes)
			if err == nil {
				_, err = f.Seek(0, 0)
			}
			if err == nil {
				err = view.Install(r.Context(), f, r.Header.Get(rpc.BaseHeader))
			}
		default:
			err = errors.New("expected GET or PUT")
		}
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, filetree.ErrArchiveLimit) {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, err.Error(), status)
		}
	default:
		http.NotFound(w, r)
	}
}

func (w sessionWorker) forkFiles(out http.ResponseWriter, r *http.Request, id string) {
	err := w.b.Manager.WithForkView(r.Context(), id, func(v workspace.View, base string) {
		serveForkFiles(out, r, v, base)
	})
	if err != nil {
		http.Error(out, err.Error(), 409)
	}
}

func forkSizeReply(w http.ResponseWriter, f *os.File) {
	u, err := filetree.MeasureArchive(f)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	w.Header().Set("X-Basalt-Fork-Bytes", strconv.FormatInt(u.Bytes, 10))
	w.Header().Set("X-Basalt-Fork-Paths", strconv.FormatInt(u.Paths, 10))
	w.WriteHeader(http.StatusOK)
}
