package data

import (
	"context"
	"time"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
)

// eventPruneBatch is how many events Prune looks at in one transaction.
var eventPruneBatch = 1000

// eventPruneLock is the advisory lock of the process that prunes.
const eventPruneLock = 0x666c796e6e6576 // "flynnev"

// eventPruneQuery looks at the $3 events after the id $1 and deletes the ones from before $2
// that nothing reads any more. It returns the last id, how many it deleted, and whether there
// was one from before $2. These stay:
//   - the newest event of a deployment: deployment_status reads it, for as long as there is
//     the deployment
//   - every event of a deployment that is not finished: the worker reads when it began to roll back
//   - the events of a job that is not over: their unique_id stops a second one for the same state
const eventPruneQuery = `
WITH batch AS (
	SELECT event_id, object_type, object_id, created_at FROM events WHERE event_id > $1 ORDER BY event_id LIMIT $3
), deleted AS (
	DELETE FROM events e USING batch b
	WHERE e.event_id = b.event_id AND b.created_at < $2 AND CASE
		WHEN b.object_type = 'deployment' THEN
			EXISTS (SELECT 1 FROM events n WHERE n.object_type = 'deployment'
				AND n.object_id::uuid = b.object_id::uuid AND n.created_at > b.created_at)
			AND NOT EXISTS (SELECT 1 FROM deployments d WHERE d.deployment_id = b.object_id::uuid AND d.finished_at IS NULL)
		WHEN b.object_type IN ('job', 'crash_loop') THEN
			NOT EXISTS (SELECT 1 FROM job_cache j WHERE j.state NOT IN ('down', 'crashed', 'failed')
				AND j.job_id = CASE WHEN b.object_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' THEN b.object_id::uuid END)
		ELSE true
	END
	RETURNING 1
)
SELECT COALESCE((SELECT max(event_id) FROM batch), 0), (SELECT count(*) FROM deleted),
	COALESCE((SELECT bool_or(created_at < $2) FROM batch), false)`

// Prune deletes the events that are older than so many days, in small transactions with a
// pause between them, and returns how many. 0 days keeps all. It does nothing while another
// process prunes.
func (r *EventRepo) Prune(ctx context.Context, days int, pause time.Duration) (deleted int64, err error) {
	if days <= 0 {
		return 0, nil
	}
	before := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	var last int64
	for {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		n, next, more, err := r.pruneBatch(last, before)
		if err != nil {
			return deleted, err
		}
		deleted += n
		if !more {
			return deleted, nil
		}
		last = next
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}

func (r *EventRepo) pruneBatch(last int64, before time.Time) (deleted, next int64, more bool, err error) {
	tx, err := r.db.Begin()
	if err != nil {
		return 0, 0, false, err
	}
	var locked bool
	if err := tx.QueryRow("SELECT pg_try_advisory_xact_lock($1)", int64(eventPruneLock)).Scan(&locked); err != nil || !locked {
		tx.Rollback()
		return 0, 0, false, err
	}
	if err := tx.QueryRow(eventPruneQuery, last, before, eventPruneBatch).Scan(&next, &deleted, &more); err != nil {
		tx.Rollback()
		return 0, 0, false, err
	}
	return deleted, next, more, tx.Commit()
}

// GetEventRetention reads cluster_settings.event_retention_days.
func (r *TenancyRepo) GetEventRetention() (int, error) {
	if r == nil || r.db == nil {
		return 0, ErrNotFound
	}
	var days int
	err := r.db.QueryRow(`SELECT event_retention_days FROM cluster_settings WHERE id = 1`).Scan(&days)
	if err == pgx.ErrNoRows {
		return ct.DefaultEventRetentionDays, nil
	}
	return days, err
}

// SetEventRetention writes cluster_settings.event_retention_days only.
func (r *TenancyRepo) SetEventRetention(days int) error {
	if r == nil || r.db == nil {
		return ErrNotFound
	}
	return r.db.Exec(`UPDATE cluster_settings SET event_retention_days = $1 WHERE id = 1`, days)
}
