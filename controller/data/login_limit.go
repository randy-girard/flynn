package data

import (
	"time"

	"github.com/randy-girard/flynn/pkg/postgres"
)

// LoginLimitRepo has the failed sign-ins that all controller processes count
// together (CORE-31-F1). A row is a point in time under a key: when a bucket
// has refilled, or when an address is no longer known. The keys are hashes; the
// callers of a sign-in choose what is in them. Every time is the database's, as
// the clocks of the hosts differ.
type LoginLimitRepo struct {
	db *postgres.DB
}

func NewLoginLimitRepo(db *postgres.DB) *LoginLimitRepo {
	return &LoginLimitRepo{db: db}
}

// Remaining is how long each key still has. A key that has nothing left is
// not in the result.
func (r *LoginLimitRepo) Remaining(keys []string) (map[string]time.Duration, error) {
	rows, err := r.db.Query(`SELECT key, extract(epoch FROM until - now())::float8 FROM login_limits WHERE key = ANY($1::text[]) AND until > now()`, keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	left := map[string]time.Duration{}
	for rows.Next() {
		var key string
		var seconds float64
		if err := rows.Scan(&key, &seconds); err != nil {
			return nil, err
		}
		left[key] = time.Duration(seconds * float64(time.Second))
	}
	return left, rows.Err()
}

// Extend adds every[i] to what keys[i] still has, but does not let it have more
// than full[i]. The rows are locked in the order of the keys, so that two calls
// do not wait for each other.
func (r *LoginLimitRepo) Extend(keys []string, every, full []time.Duration) error {
	return r.db.Exec(`
INSERT INTO login_limits AS l (key, until)
SELECT key, now() + every * interval '1 second'
FROM unnest($1::text[], $2::float8[]) AS t (key, every) ORDER BY key
ON CONFLICT (key) DO UPDATE
SET until = LEAST(GREATEST(l.until, now()) + (EXCLUDED.until - now()),
	now() + (SELECT f FROM unnest($1::text[], $3::float8[]) AS t (k, f) WHERE k = l.key) * interval '1 second')`,
		keys, seconds(every), seconds(full))
}

func seconds(ds []time.Duration) []float64 {
	out := make([]float64, len(ds))
	for i, d := range ds {
		out[i] = d.Seconds()
	}
	return out
}

// Keep lets key have ttl from now. It writes only when that is at least a
// tenth more than it still has.
func (r *LoginLimitRepo) Keep(key string, ttl time.Duration) error {
	return r.db.Exec(`
INSERT INTO login_limits (key, until) VALUES ($1, now() + $2::float8 * interval '1 second')
ON CONFLICT (key) DO UPDATE SET until = EXCLUDED.until
WHERE login_limits.until < now() + $2::float8 * interval '0.9 seconds'`, key, ttl.Seconds())
}

// Sweep deletes the rows that have nothing left. It leaves out the ones that
// a sign-in is writing.
func (r *LoginLimitRepo) Sweep() error {
	return r.db.Exec(`
DELETE FROM login_limits WHERE key IN (
	SELECT key FROM login_limits WHERE until <= now() FOR UPDATE SKIP LOCKED
)`)
}
