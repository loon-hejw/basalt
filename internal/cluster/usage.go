package cluster

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/metering"
)

func (s *server) usage(w http.ResponseWriter, r *http.Request, p Principal) error {
	q := r.URL.Query()
	if tenant := q.Get("tenant"); tenant != "" && tenant != p.Tenant {
		return problem(403, "tenant not authorized")
	}
	after := q.Get("after")
	if after != "" && !id.Valid(after) {
		return problem(400, "invalid usage cursor")
	}
	limit := 100
	var err error
	if q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > 1000 {
			return problem(400, "limit must be between 1 and 1000")
		}
	}
	until := time.Now().UTC()
	if q.Has("until") {
		until, err = time.Parse(time.RFC3339Nano, q.Get("until"))
		if err != nil || until.After(time.Now()) {
			return problem(400, "until must be an RFC3339 timestamp in the past")
		}
	}
	from := until.Add(-24 * time.Hour)
	if q.Has("from") {
		from, err = time.Parse(time.RFC3339Nano, q.Get("from"))
		if err != nil || !from.Before(until) {
			return problem(400, "from must precede until")
		}
	}
	st, ok := s.store.(store)
	if !ok {
		return errors.New("usage storage unavailable")
	}
	rows, err := metering.Query(r.Context(), st.db, p.Tenant, p.Owner, after, from, until, limit+1)
	if err != nil {
		return err
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[limit-1].Sandbox
		w.Header().Set("X-Basalt-Next", next)
	}
	if r.Header.Get("Accept") == "application/x-ndjson" {
		w.Header().Set("Content-Type", "application/x-ndjson")
		enc := json.NewEncoder(w)
		for _, row := range rows {
			if err := enc.Encode(row); err != nil {
				panic(http.ErrAbortHandler)
			}
		}
		return nil
	}
	jsonReply(w, 200, map[string]any{"tenant": p.Tenant, "owner": p.Owner, "from": from, "until": until, "items": rows, "next": next})
	return nil
}
