package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hejw/basalt/internal/cachemount"
	"github.com/hejw/basalt/internal/core/id"
)

const OpCacheDigest = "dependency-cache-digest"
const GuestCachePath = "/dependency-cache/v2/"
const GuestCacheSeqHeader = "X-Basalt-Cache-Seq"
const guestCacheHeader = "X-Basalt-Guest-Caches"

type GuestCache struct {
	Lease    string `json:"lease"`
	Tool     string `json:"tool"`
	ReadOnly bool   `json:"readonly,omitempty"`
	Seq      uint64 `json:"-"` // transfer ordering, never part of a workload mount
}

func (c GuestCache) Valid() bool {
	return id.Valid(c.Lease) && (cachemount.Mount{Tool: c.Tool}).Variable() != ""
}

type cachesKey struct{}

func WithGuestCaches(ctx context.Context, caches []GuestCache) context.Context {
	return context.WithValue(ctx, cachesKey{}, caches)
}
func GuestCaches(ctx context.Context) []GuestCache {
	c, _ := ctx.Value(cachesKey{}).([]GuestCache)
	return c
}

func attachGuestCaches(ctx context.Context, headers http.Header) {
	if c := GuestCaches(ctx); len(c) > 0 {
		raw, _ := json.Marshal(c)
		headers.Set(guestCacheHeader, string(raw))
	}
}

// The host-only guest listener accepts the supervisor's mounts. The public
// stage forwarder and tool servers construct fresh outbound requests.
func WithGuestCacheRoutes(next, transfer http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, GuestCachePath) {
			_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
			transfer.ServeHTTP(w, r)
			return
		}
		if raw := r.Header.Get(guestCacheHeader); raw != "" {
			var c []GuestCache
			if err := json.Unmarshal([]byte(raw), &c); err != nil || len(c) > 3 {
				http.Error(w, "invalid guest cache mounts", 400)
				return
			}
			seen := map[string]bool{}
			for _, m := range c {
				if !m.Valid() || seen[m.Tool] {
					http.Error(w, "invalid guest cache mount", 400)
					return
				}
				seen[m.Tool] = true
			}
			r = r.WithContext(WithGuestCaches(r.Context(), c))
		}
		next.ServeHTTP(w, r)
	})
}

func (c *Client) CacheTransfer(ctx context.Context, method string, cache GuestCache, limit int64, body io.Reader) (io.ReadCloser, error) {
	if !cache.Valid() {
		return nil, errors.New("invalid guest cache mount")
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://sandbox"+GuestCachePath+cache.Lease+"/"+cache.Tool, body)
	if err != nil {
		return nil, err
	}
	if method == http.MethodPut || method == http.MethodDelete {
		req.Header.Set(GuestCacheSeqHeader, strconv.FormatUint(cache.Seq, 10))
	}
	req.Header.Set(StageLimitHeader, strconv.FormatInt(limit, 10))
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		return nil, fmt.Errorf("guest cache %s: %s: %s", method, res.Status, strings.TrimSpace(string(b)))
	}
	return res.Body, nil
}
