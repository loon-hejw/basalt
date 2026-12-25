package cluster

import (
	"context"
	"time"

	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
)

func shouldHibernate(t Task, lastUsed, now time.Time) bool {
	return !t.Deleting && t.State == taskstate.Running && t.Spec.Kind == "session" &&
		t.Spec.backend() == driver.MicroVM && t.Spec.IdleHibernateSeconds > 0 &&
		!lastUsed.IsZero() && now.Sub(lastUsed) >= time.Duration(t.Spec.IdleHibernateSeconds)*time.Second
}

func shouldAutoWake(t Task) bool {
	return !t.Deleting && t.State == taskstate.Paused && t.Spec.Kind == "session" &&
		t.Spec.backend() == driver.MicroVM && t.Spec.IdleHibernateSeconds > 0
}

func (s *server) sweepIdleSandboxes(ctx context.Context) int {
	st, err := s.pgStore()
	if err != nil {
		return 0
	}
	rows, err := st.db.QueryContext(ctx, `SELECT id, last_used FROM lksb_tasks
		WHERE state=$1 AND NOT deleting AND COALESCE((spec->>'idle_hibernate_seconds')::int, 0) > 0`, taskstate.Running)
	if err != nil {
		return 0
	}
	defer rows.Close()
	now, paused := time.Now().UTC(), 0
	for rows.Next() {
		var taskID string
		var lastUsed time.Time
		if rows.Scan(&taskID, &lastUsed) != nil {
			continue
		}
		t, err := scanTask(st.db.QueryRowContext(ctx, "SELECT "+columns+" FROM lksb_tasks WHERE id=$1", taskID))
		if err != nil || !shouldHibernate(t, lastUsed, now) {
			continue
		}
		if _, err := st.beginMemory(ctx, t, taskstate.Pausing, false); err != nil {
			continue
		}
		if out, err := s.sendCommand(ctx, command{Op: opPause, Task: t}); err == nil && out.Error == "" {
			paused++
		}
	}
	return paused
}
