package router

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

type CellConfig struct {
	ID           string `json:"id"`
	Endpoint     string `json:"endpoint"`
	MaxSandboxes int    `json:"max_sandboxes"`
}

type cellState struct {
	cfg          CellConfig
	targetURL    *url.URL
	healthy      bool
	freeCapacity int
	cachedCPs    map[string]bool
	reverseProxy *httputil.ReverseProxy
}

type cellResult struct {
	CellID   string   `json:"cell_id"`
	BatchID  string   `json:"batch_id,omitempty"`
	Children []string `json:"children,omitempty"`
	Error    string   `json:"error,omitempty"`
}

type FleetRouter struct {
	mu           sync.RWMutex
	cells        map[string]*cellState
	sandboxOwner map[string]string
	client       *http.Client
	fanoutTotal  atomic.Uint64
}

func NewFleetRouter(cfgs []CellConfig, transport http.RoundTripper) (*FleetRouter, error) {
	transport = cmp.Or[http.RoundTripper](transport, http.DefaultTransport)
	r := &FleetRouter{
		cells: make(map[string]*cellState, len(cfgs)), sandboxOwner: map[string]string{},
		client: &http.Client{Transport: transport},
	}
	for _, c := range cfgs {
		if c.ID == "" || c.Endpoint == "" {
			return nil, fmt.Errorf("invalid cell config: %+v", c)
		}
		u, err := url.Parse(c.Endpoint)
		if err != nil {
			return nil, err
		}
		rp := httputil.NewSingleHostReverseProxy(u)
		rp.Transport = transport
		r.cells[c.ID] = &cellState{
			cfg: c, targetURL: u, healthy: true, freeCapacity: c.MaxSandboxes,
			cachedCPs: map[string]bool{}, reverseProxy: rp,
		}
	}
	return r, nil
}

func (r *FleetRouter) SetCellHealth(cellID string, healthy bool, freeCap int, cachedCheckpoints []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.cells[cellID]
	if !ok {
		return
	}
	c.healthy, c.freeCapacity = healthy, freeCap
	c.cachedCPs = make(map[string]bool, len(cachedCheckpoints))
	for _, cp := range cachedCheckpoints {
		c.cachedCPs[cp] = true
	}
}

func (r *FleetRouter) RegisterSandboxCell(sandboxID, cellID string) {
	r.mu.Lock()
	r.sandboxOwner[sandboxID] = cellID
	r.mu.Unlock()
}

func (r *FleetRouter) PlanFanout(checkpointID string, count int) (map[string]int, error) {
	if count <= 0 {
		return nil, fmt.Errorf("invalid clone count %d", count)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	type cand struct {
		id         string
		free, take int
		warm       bool
	}
	var list []cand
	total := 0
	for _, c := range r.cells {
		if c.healthy && c.freeCapacity > 0 {
			list = append(list, cand{id: c.cfg.ID, free: c.freeCapacity, warm: c.cachedCPs[checkpointID]})
			total += c.freeCapacity
		}
	}
	if total < count {
		return nil, fmt.Errorf("insufficient fleet capacity: need %d, free %d", count, total)
	}
	slices.SortFunc(list, func(a, b cand) int {
		if a.warm != b.warm {
			if a.warm {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(b.free, a.free), strings.Compare(a.id, b.id))
	})
	rem := count
	for _, warm := range []bool{true, false} {
		for progressed := true; rem > 0 && progressed; {
			progressed = false
			for i := range list {
				if list[i].warm == warm && rem > 0 && list[i].take < list[i].free {
					list[i].take++
					rem--
					progressed = true
				}
			}
		}
	}
	out := make(map[string]int, len(list))
	for _, c := range list {
		if c.take > 0 {
			out[c.id] = c.take
		}
	}
	return out, nil
}

func (r *FleetRouter) resolveCellForSandbox(sandboxID string) (*cellState, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if prefix, _, ok := strings.Cut(sandboxID, "-"); ok && prefix != "" {
		if c, ok := r.cells[prefix]; ok && c.healthy {
			return c, true
		}
	}
	if cid, ok := r.sandboxOwner[sandboxID]; ok {
		if c, ok := r.cells[cid]; ok && c.healthy {
			return c, true
		}
	}
	return nil, false
}

func (r *FleetRouter) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /metrics", r.serveMetrics)
	mux.HandleFunc("POST /v1/checkpoints/{id}/clone", r.handleFleetClone)
	mux.HandleFunc("/v1/sandboxes/{id}", r.proxySandbox)
	mux.HandleFunc("/v1/sandboxes/{id}/{rest...}", r.proxySandbox)
	return mux
}

func (r *FleetRouter) serveMetrics(w http.ResponseWriter, _ *http.Request) {
	r.mu.RLock()
	healthy, freeCap := 0, 0
	for _, c := range r.cells {
		if c.healthy {
			healthy++
			freeCap += c.freeCapacity
		}
	}
	r.mu.RUnlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "basalt_fleet_cells_healthy %d\nbasalt_fleet_free_capacity %d\nbasalt_fleet_rollout_fanout_total %d\n",
		healthy, freeCap, r.fanoutTotal.Load())
}

func (r *FleetRouter) proxySandbox(w http.ResponseWriter, req *http.Request) {
	cell, ok := r.resolveCellForSandbox(req.PathValue("id"))
	if !ok {
		http.Error(w, "sandbox cell not found or unhealthy", http.StatusBadGateway)
		return
	}
	cell.reverseProxy.ServeHTTP(w, req)
}

func (r *FleetRouter) cloneOnCell(ctx context.Context, c *cellState, cpID string, count, ttl int, auth, idem string) cellResult {
	payload, _ := json.Marshal(map[string]any{"count": count, "ttl_seconds": ttl})
	subReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(c.cfg.Endpoint, "/")+"/v1/checkpoints/"+cpID+"/clone", bytes.NewReader(payload))
	if err != nil {
		return cellResult{CellID: c.cfg.ID, Error: err.Error()}
	}
	subReq.Header.Set("Content-Type", "application/json")
	if auth != "" {
		subReq.Header.Set("Authorization", auth)
	}
	if idem != "" {
		subReq.Header.Set("Idempotency-Key", idem+"-"+c.cfg.ID)
	}
	resp, err := r.client.Do(subReq)
	if err != nil {
		return cellResult{CellID: c.cfg.ID, Error: err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return cellResult{CellID: c.cfg.ID, Error: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))}
	}
	var sub struct {
		ID       string   `json:"id"`
		Children []string `json:"children"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&sub)
	return cellResult{CellID: c.cfg.ID, BatchID: sub.ID, Children: sub.Children}
}

func (r *FleetRouter) handleFleetClone(w http.ResponseWriter, req *http.Request) {
	cpID := req.PathValue("id")
	var body struct {
		Count      int `json:"count"`
		TTLSeconds int `json:"ttl_seconds,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(req.Body, 4096)).Decode(&body); err != nil || body.Count <= 0 {
		http.Error(w, "invalid clone request", http.StatusBadRequest)
		return
	}
	plan, err := r.PlanFanout(cpID, body.Count)
	if err != nil {
		http.Error(w, err.Error(), http.StatusTooManyRequests)
		return
	}
	r.fanoutTotal.Add(1)
	var wg sync.WaitGroup
	var mu sync.Mutex
	results := make([]cellResult, 0, len(plan))
	var allChildren []string
	idem, auth := req.Header.Get("Idempotency-Key"), req.Header.Get("Authorization")
	for cellID, n := range plan {
		r.mu.RLock()
		cell := r.cells[cellID]
		r.mu.RUnlock()
		wg.Go(func() {
			res := r.cloneOnCell(req.Context(), cell, cpID, n, body.TTLSeconds, auth, idem)
			mu.Lock()
			results = append(results, res)
			for _, cid := range res.Children {
				allChildren = append(allChildren, cid)
				r.RegisterSandboxCell(cid, cell.cfg.ID)
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"checkpoint_id": cpID, "requested_count": body.Count, "children": allChildren, "cells": results,
	})
}

func (r *FleetRouter) Close(_ context.Context) error { r.client.CloseIdleConnections(); return nil }
