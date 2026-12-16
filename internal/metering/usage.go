// Package metering accounts for sandbox allocations managed by the standalone controller.
package metering

import (
	"context"
	"database/sql"
	"time"
)

// Each change and its event are committed in the same transaction. Sequences
// are local to a sandbox and serialized by the writer of its lifecycle row.
const Schema = `
CREATE TABLE IF NOT EXISTS lksb_usage_events (
 tenant text NOT NULL, owner text NOT NULL, sandbox_id text NOT NULL, driver text NOT NULL,
 seq bigint NOT NULL, event_type text NOT NULL, occurred_at timestamptz NOT NULL,
 vcpu numeric NOT NULL, memory_mib int NOT NULL, disk_gib int NOT NULL,
 PRIMARY KEY (tenant,owner,sandbox_id,seq)
);
CREATE OR REPLACE FUNCTION lksb_usage_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'usage events are immutable'; END $$;
CREATE OR REPLACE TRIGGER usage_immutable BEFORE UPDATE OR DELETE ON lksb_usage_events
 FOR EACH ROW EXECUTE FUNCTION lksb_usage_immutable();
CREATE OR REPLACE TRIGGER usage_no_truncate BEFORE TRUNCATE ON lksb_usage_events
 FOR EACH STATEMENT EXECUTE FUNCTION lksb_usage_immutable();
CREATE OR REPLACE FUNCTION lksb_usage_transition() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE event text; running boolean; held boolean; prev_event text;
BEGIN
 IF NEW.tenant='@basalt-warm-pool' OR (OLD.state=NEW.state AND OLD.tenant=NEW.tenant) THEN RETURN NULL; END IF;
 SELECT event_type INTO prev_event FROM lksb_usage_events
  WHERE tenant=NEW.tenant AND owner=NEW.owner AND sandbox_id=NEW.id ORDER BY seq DESC LIMIT 1;
 CASE
 WHEN NEW.state='running' AND OLD.state='resuming' THEN event:='resumed';
 WHEN NEW.state='running' AND OLD.state IN ('starting','binding','forking','recovery') THEN
  IF prev_event IN ('started','resumed') THEN RETURN NULL; END IF;
  event:='started';
 WHEN NEW.state='paused' AND OLD.state='pausing' THEN event:='paused';
 WHEN NEW.state='stopped' OR (NEW.state='removing' AND OLD.state IN ('stopping','recovery','running')) THEN
  IF prev_event IS NULL OR prev_event IN ('stopped','deleted') THEN RETURN NULL; END IF;
  event:='stopped';
 WHEN NEW.state IN ('completed','deleted','failed') AND NOT NEW.provisioned THEN
  IF prev_event IS NULL OR prev_event='deleted' THEN RETURN NULL; END IF;
  event:='deleted';
 ELSE RETURN NULL;
 END CASE;
 running:=event IN ('started','resumed');
 held:=NEW.provisioned AND event<>'deleted';
 INSERT INTO lksb_usage_events(tenant,owner,sandbox_id,driver,seq,event_type,occurred_at,vcpu,memory_mib,disk_gib)
 SELECT NEW.tenant,NEW.owner,NEW.id,COALESCE(NULLIF(NEW.spec->>'driver',''),'microvm'),
 COALESCE(max(seq),0)+1,event,clock_timestamp(),
 CASE WHEN running THEN COALESCE((NEW.spec->>'cpus')::numeric,0) ELSE 0 END,
 CASE WHEN running THEN COALESCE((NEW.spec->>'memory_mib')::int,0) ELSE 0 END,
 CASE WHEN held THEN COALESCE((NEW.spec->>'disk_gib')::int,0) ELSE 0 END
 FROM lksb_usage_events WHERE tenant=NEW.tenant AND owner=NEW.owner AND sandbox_id=NEW.id;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER usage_transition AFTER UPDATE OF state,tenant ON lksb_tasks
 FOR EACH ROW EXECUTE FUNCTION lksb_usage_transition();
`

type Usage struct {
	Sandbox          string  `json:"sandbox_id"`
	Driver           string  `json:"driver"`
	VCPUSeconds      float64 `json:"vcpu_seconds"`
	MemoryMiBSeconds float64 `json:"mem_mib_seconds"`
	DiskGiBHours     float64 `json:"disk_gib_hours"`
}

func Query(ctx context.Context, db *sql.DB, tenant, owner, after string, from, until time.Time, limit int) ([]Usage, error) {
	rows, err := db.QueryContext(ctx, `WITH periods AS (
		SELECT *,lead(occurred_at,1,$4) OVER (PARTITION BY sandbox_id ORDER BY seq) AS next_at
		FROM lksb_usage_events WHERE tenant=$1 AND owner=$2 AND occurred_at<$4 AND sandbox_id>$5
	), clipped AS (
		SELECT *,extract(epoch FROM least(next_at,$4)-greatest(occurred_at,$3)) AS seconds
		FROM periods WHERE next_at>$3 AND event_type<>'deleted'
	)
	SELECT sandbox_id,driver,sum(vcpu*seconds),sum(memory_mib*seconds),sum(disk_gib*seconds)/3600
	FROM clipped GROUP BY sandbox_id,driver
	HAVING sum(vcpu*seconds)>0 OR sum(memory_mib*seconds)>0 OR sum(disk_gib*seconds)>0
	ORDER BY sandbox_id LIMIT $6`, tenant, owner, from, until, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Usage{}
	for rows.Next() {
		var u Usage
		if err := rows.Scan(&u.Sandbox, &u.Driver, &u.VCPUSeconds, &u.MemoryMiBSeconds, &u.DiskGiBHours); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
