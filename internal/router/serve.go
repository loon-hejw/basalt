package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"
)

// Run starts the multi-cell fleet rollout and sandbox HTTP router until ctx is cancelled.
func Run(ctx context.Context, listen, cellsFile string) error {
	var cfgs []CellConfig
	if cellsFile != "" {
		raw, err := os.ReadFile(cellsFile)
		if err != nil {
			return fmt.Errorf("read cells config: %w", err)
		}
		if err := json.Unmarshal(raw, &cfgs); err != nil {
			return fmt.Errorf("parse cells config: %w", err)
		}
	}
	r, err := NewFleetRouter(cfgs, nil)
	if err != nil {
		return fmt.Errorf("init fleet router: %w", err)
	}
	defer r.Close(context.Background())
	srv := &http.Server{
		Addr:              listen,
		Handler:           r.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	log.Printf("basalt-sandbox router listening on %s (%d cells)", listen, len(cfgs))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
