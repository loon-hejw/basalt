package health

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
)

type State struct {
	tunnelReady, synced, healthy                  atomic.Bool
	peersCount, servicesCount, reconciles, errors atomic.Int64
	mu                                            sync.RWMutex
	driver, lastErr                               string
}

func NewState(driver string) *State {
	s := &State{driver: driver}
	s.healthy.Store(true)
	return s
}

func (s *State) SetTunnelReady(v bool)  { s.tunnelReady.Store(v) }
func (s *State) SetSynced(v bool)       { s.synced.Store(v) }
func (s *State) SetPeersCount(n int)    { s.peersCount.Store(int64(n)) }
func (s *State) SetServicesCount(n int) { s.servicesCount.Store(int64(n)) }
func (s *State) Ready() bool            { return s.tunnelReady.Load() && s.synced.Load() && s.healthy.Load() }

func (s *State) RecordReconcile(err error) {
	s.reconciles.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.errors.Add(1)
		s.lastErr = err.Error()
		s.healthy.Store(false)
		return
	}
	s.lastErr = ""
	s.healthy.Store(true)
}

func (s *State) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.RLock()
		driver, lastErr := s.driver, s.lastErr
		s.mu.RUnlock()
		ready := s.Ready()
		w.Header().Set("Content-Type", "application/json")
		if !ready {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ready": ready, "driver": driver, "tunnel_ready": s.tunnelReady.Load(),
			"synced": s.synced.Load(), "healthy": s.healthy.Load(),
			"peers": s.peersCount.Load(), "services": s.servicesCount.Load(), "last_error": lastErr,
		})
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		readyVal := 0
		if s.Ready() {
			readyVal = 1
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintf(w, "basalt_net_bridge_ready %d\nbasalt_net_bridge_peers %d\nbasalt_net_bridge_services %d\nbasalt_net_bridge_reconciles_total %d\nbasalt_net_bridge_errors_total %d\n",
			readyVal, s.peersCount.Load(), s.servicesCount.Load(), s.reconciles.Load(), s.errors.Load())
	})
	return mux
}
