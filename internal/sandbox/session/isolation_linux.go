package session

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/driver/container/isolation"
)

func (m *Manager) platformIsolation(ctx context.Context) (string, error) {
	if err := m.probeImageIsolation(ctx); err == nil {
		return "userns", nil
	} else {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if !m.HasBundle() || os.Geteuid() == 0 || isolation.LandlockABI() < 3 {
			return "", fmt.Errorf("userns isolation unavailable, no offline Landlock backend: %w", err)
		}
		return "landlock", nil
	}
}
func (m *Manager) chooseIsolation(ctx context.Context, w *Workload) error {
	p := w.Spec.Policy
	w.Isolation = "userns"
	if p == nil {
		return nil
	}
	mode := m.isolation
	if mode == "" {
		var err error
		mode, err = m.platformIsolation(ctx)
		if err != nil {
			return err
		}
	}
	if mode == "landlock" && !p.AllowLandlock {
		return errors.New("user namespace unavailable; this policy requires full isolation")
	}
	if mode == "landlock" && (w.Spec.Image != "" || w.Spec.Network == driver.NetEgress || !m.HasBundle() || len(w.Spec.CacheMounts) > 0) {
		return errors.New("Landlock process mode requires an offline bundle without OCI, credentials or cache mounts")
	}
	w.Isolation = mode
	return nil
}
