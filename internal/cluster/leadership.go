package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/lib/pq"
)

const notifySchema = `
CREATE OR REPLACE FUNCTION lksb_changed() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM pg_notify('lksb_' || md5(TG_TABLE_SCHEMA), '');
 RETURN NULL;
END $$;
DO $$ DECLARE rel text;
BEGIN
 FOREACH rel IN ARRAY ARRAY['lksb_tasks','lksb_nodes','lksb_warm_members','lksb_sandbox_claims'] LOOP
  EXECUTE format('CREATE OR REPLACE TRIGGER lksb_changed AFTER INSERT OR UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION lksb_changed()', rel);
 END LOOP;
END $$;`

func initializeSchema(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockScope(ctx, tx, "schema/migration"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *server) listenChanges(ctx context.Context, db *sql.DB, dsn string) error {
	var channel string
	if err := db.QueryRowContext(ctx, "SELECT 'lksb_' || md5(current_schema())").Scan(&channel); err != nil {
		return err
	}
	l := pq.NewListener(dsn, 100*time.Millisecond, 3*time.Second, nil)
	if err := l.Listen(channel); err != nil {
		l.Close()
		return err
	}
	go func() {
		defer l.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-l.Notify:
				if !ok {
					return
				}
				s.notify()
			}
		}
	}()
	return nil
}

// Only the owner of the live database session can dispatch work. API requests
// inherit the term's cancellation so a demoted controller drains its RPCs.
type leadership struct {
	term atomic.Pointer[context.Context]
}

func (l *leadership) handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		term := l.term.Load()
		if term == nil || (*term).Err() != nil {
			w.Header().Set("X-Basalt-Role", "standby")
			if r.URL.Path == "/healthz" {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Retry-After", "1")
			http.Error(w, "standby", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("X-Basalt-Role", "active")
		ctx, cancel := context.WithCancel(r.Context())
		stop := context.AfterFunc(*term, cancel)
		defer stop()
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

var errStandby = errors.New("another controller owns this schema")

func (l *leadership) run(ctx context.Context, db *sql.DB, s *server) {
	tick := time.NewTicker(400 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		conn, err := leader(ctx, db)
		if err == nil {
			l.hold(ctx, conn, s)
		} else if !errors.Is(err, errStandby) && ctx.Err() == nil {
			log.Printf("sandbox leader election: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}

func (l *leadership) hold(ctx context.Context, conn *sql.Conn, s *server) {
	// An advisory lock is session scoped. Physically discard this connection
	// before re-election instead of returning a locked session to database/sql.
	defer conn.Close()
	defer conn.Raw(func(any) error { return driver.ErrBadConn })
	term, cancel := context.WithCancel(ctx)
	if st, ok := s.store.(store); ok && st.db != nil {
		if err := s.configurePools(term, st); err != nil {
			cancel()
			log.Printf("sandbox warm pools: %v", err)
			return
		}
	}
	done := make(chan error, 1)
	l.term.Store(&term)
	go func() { done <- s.loop(term, func(context.Context) error { return nil }) }()
	tick := time.NewTicker(400 * time.Millisecond)
	defer tick.Stop()
	defer func() { l.term.Store(nil); cancel() }()
	for {
		select {
		case <-ctx.Done():
			cancel()
			<-done
			return
		case err := <-done:
			if err != nil && term.Err() == nil {
				log.Printf("sandbox reconciliation stopped: %v", err)
			}
			return
		case <-tick.C:
			probe, stop := context.WithTimeout(term, time.Second)
			var held bool
			err := conn.QueryRowContext(probe,
				"SELECT EXISTS (SELECT 1 FROM pg_locks WHERE pid=pg_backend_pid() AND locktype='advisory' AND classid=hashtext(current_database() || current_schema()) AND objid=19021 AND granted)").Scan(&held)
			stop()
			if err != nil || !held {
				cancel()
				<-done
				return
			}
		}
	}
}
