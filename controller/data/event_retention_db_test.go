package data

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
)

type retentionDB struct {
	*testing.T
	db           *postgres.DB
	repo         *EventRepo
	app, release string
}

func newRetentionDB(t *testing.T, name string) *retentionDB {
	secretsDB(t, name)
	r := &retentionDB{T: t, db: secretsPool(t, name, secretsAppName, PrepareStatements), app: random.UUID(), release: random.UUID()}
	r.repo = NewEventRepo(r.db)
	r.exec("INSERT INTO apps (app_id, name) VALUES ($1, $2)", r.app, "retention")
	r.exec("INSERT INTO releases (release_id, app_id) VALUES ($1, $2)", r.release, r.app)
	r.exec("DELETE FROM events")
	return r
}

func (r *retentionDB) exec(sql string, args ...interface{}) {
	r.Helper()
	if err := r.db.Exec(sql, args...); err != nil {
		r.Fatal(err)
	}
}

// event adds one that is so many days old.
func (r *retentionDB) event(days int, objectType, objectID, uniqueID, data string) (id int64) {
	r.Helper()
	if err := r.db.QueryRow(`INSERT INTO events (app_id, object_type, object_id, unique_id, data, created_at)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5::text::jsonb, now() - $6::int * interval '1 day') RETURNING event_id`,
		r.app, objectType, objectID, uniqueID, data, days).Scan(&id); err != nil {
		r.Fatal(err)
	}
	return id
}

func (r *retentionDB) deployment(finished bool) string {
	r.Helper()
	id := random.UUID()
	r.exec(`INSERT INTO deployments (deployment_id, app_id, new_release_id, strategy, started_at, finished_at, type)
		VALUES ($1, $2, $3, 'all-at-once', now(), CASE WHEN $4 THEN now() END, 'code')`, id, r.app, r.release, finished)
	return id
}

func (r *retentionDB) status(deployment string) (s string) {
	r.Helper()
	if err := r.db.QueryRow("SELECT COALESCE(deployment_status($1), '')", deployment).Scan(&s); err != nil {
		r.Fatal(err)
	}
	return s
}

func (r *retentionDB) left() map[int64]bool {
	r.Helper()
	rows, err := r.db.Query("SELECT event_id FROM events")
	if err != nil {
		r.Fatal(err)
	}
	defer rows.Close()
	ids := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			r.Fatal(err)
		}
		ids[id] = true
	}
	return ids
}

func (r *retentionDB) prune(days int) int64 {
	r.Helper()
	n, err := r.repo.Prune(context.Background(), days, 0)
	if err != nil {
		r.Fatal(err)
	}
	return n
}

// CORE-96: an event goes after the time, unless something still reads it.
func TestPruneEventsKeepsWhatIsStillNeeded(t *testing.T) {
	r := newRetentionDB(t, "controller_event_retention")
	old := eventPruneBatch
	eventPruneBatch = 3
	defer func() { eventPruneBatch = old }()

	keep, gone := map[string]int64{}, map[string]int64{}
	gone["app"] = r.event(91, "app", r.app, "", `{}`)
	gone["release"] = r.event(400, "release", r.release, "", `{}`)
	keep["young"] = r.event(89, "app", r.app, "", `{}`)

	done := r.deployment(true)
	gone["first of a deployment"] = r.event(200, "deployment", done, "", `{"status":"pending"}`)
	gone["middle of a deployment"] = r.event(199, "deployment", done, "", `{"status":"running"}`)
	keep["status of a deployment"] = r.event(198, "deployment", done, "", `{"status":"complete"}`)
	recent := r.deployment(true)
	gone["old event of a deployment with a new one"] = r.event(91, "deployment", recent, "", `{"status":"running"}`)
	keep["new status"] = r.event(1, "deployment", recent, "", `{"status":"failed"}`)
	running := r.deployment(false)
	keep["rolls back"] = r.event(120, "deployment", running, "", `{"status":"running","rolling_back":"true"}`)
	keep["runs"] = r.event(119, "deployment", running, "", `{"status":"running"}`)

	job := func(state string) string {
		id := random.UUID()
		r.exec(`INSERT INTO job_cache (job_id, cluster_id, host_id, app_id, release_id, process_type, state) VALUES ($1, $2, 'h', $3, $4, 'web', $5)`, id, "h-"+id, r.app, r.release, state)
		return id
	}
	for _, state := range []string{"pending", "blocked", "starting", "up", "stopping"} {
		id := job(state)
		keep["job "+state] = r.event(100, "job", id, id+"|up", `{}`)
	}
	for _, state := range []string{"down", "crashed", "failed"} {
		id := job(state)
		gone["job "+state] = r.event(100, "job", id, id+"|up", `{}`)
	}
	looping := job("up")
	keep["crash loop of a job that runs"] = r.event(100, "crash_loop", looping, "crash_loop|"+looping, `{}`)
	gone["job without a row"] = r.event(100, "job", random.UUID(), "", `{}`)
	gone["job with an old kind of id"] = r.event(100, "job", "host1-"+random.UUID(), "", `{}`)
	keep["last"] = r.event(0, "app", r.app, "", `{}`)

	if n := r.prune(0); n != 0 || len(r.left()) != len(keep)+len(gone) {
		t.Fatalf("0 keeps all, but %d are gone", n)
	}
	if n := r.prune(90); n != int64(len(gone)) {
		t.Errorf("%d deleted, want %d", n, len(gone))
	}
	left := r.left()
	for name, id := range keep {
		if !left[id] {
			t.Errorf("deleted: %s", name)
		}
	}
	for name, id := range gone {
		if left[id] {
			t.Errorf("still there: %s", name)
		}
	}
	for id, want := range map[string]string{done: "complete", recent: "failed", running: "running"} {
		if got := r.status(id); got != want {
			t.Errorf("status %q, want %q", got, want)
		}
	}
	if n := r.prune(90); n != 0 {
		t.Errorf("the second time %d", n)
	}

	// A stream whose Last-Event-ID is gone goes on with what is left.
	since := gone["app"]
	events, err := r.repo.ListEvents(nil, nil, nil, nil, &since, 0)
	if err != nil || len(events) != len(keep) {
		t.Errorf("after a deleted id: %d events, %v; want %d", len(events), err, len(keep))
	}
	if _, err := r.repo.GetEvent(since); err != ErrNotFound {
		t.Errorf("a deleted event: %v", err)
	}
}

func TestOnlyOneProcessPrunesEvents(t *testing.T) {
	r := newRetentionDB(t, "controller_event_retention_lock")
	r.event(91, "app", r.app, "", `{}`)
	tx, err := r.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock($1)", eventPruneLock); err != nil {
		t.Fatal(err)
	}
	if n := r.prune(90); n != 0 {
		t.Errorf("%d deleted beside another process", n)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if n := r.prune(90); n != 1 {
		t.Errorf("%d deleted", n)
	}
	r.event(91, "app", r.app, "", `{}`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n, err := r.repo.Prune(ctx, 90, 0); n != 0 || err != context.Canceled {
		t.Errorf("stopped: %d, %v", n, err)
	}
}

// With a million rows the controller goes on writing and reading beside it.
func TestPruneAMillionEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("writes a million rows")
	}
	r := newRetentionDB(t, "controller_event_retention_million")
	const total, old, deployments = 1000000, 900000, 5000
	r.exec("ALTER TABLE events DISABLE TRIGGER USER")
	r.exec(fmt.Sprintf(`INSERT INTO events (app_id, object_type, object_id, data, created_at)
		SELECT '%s', CASE WHEN i %% 10 = 0 THEN 'deployment' ELSE 'app' END,
			CASE WHEN i %% 10 = 0 THEN md5((i / 10 %% %d)::text)::uuid::text ELSE '%s' END,
			jsonb_build_object('status', 'complete', 'text', repeat('x', 200)),
			now() - interval '1 day' * (CASE WHEN i <= %d THEN 200 ELSE 10 END) + interval '1 second' * i / 10
		FROM generate_series(1, %d) AS i`, r.app, deployments, r.app, old, total))
	// One in five has no event after the time.
	r.exec(fmt.Sprintf(`DELETE FROM events WHERE created_at > now() - interval '90 days' AND object_type = 'deployment'
		AND object_id IN (SELECT md5(i::text)::uuid::text FROM generate_series(0, %d) AS i)`, deployments/5-1))
	r.exec("ALTER TABLE events ENABLE TRIGGER USER")
	r.exec("ANALYZE events")

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var worst time.Duration
	var writes int
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			start := time.Now()
			if err := r.repo.Add(&ct.Event{AppID: r.app, ObjectType: "app", ObjectID: r.app}, map[string]string{}); err != nil {
				t.Error(err)
				return
			}
			writes++
			if d := time.Since(start); d > worst {
				worst = d
			}
		}
	}()
	start := time.Now()
	n := r.prune(90)
	took := time.Since(start)
	close(stop)
	wg.Wait()
	t.Logf("%d deleted in %s; %d writes beside it, the longest took %s", n, took, writes, worst)
	if want := int64(old - deployments/5); n != want {
		t.Errorf("%d deleted, want %d", n, want)
	}
	if writes == 0 || worst > 2*time.Second {
		t.Errorf("%d writes, the longest took %s", writes, worst)
	}
	var without int
	if err := r.db.QueryRow(fmt.Sprintf(`SELECT count(*) FROM generate_series(0, %d) AS i WHERE deployment_status(md5(i::text)::uuid) IS DISTINCT FROM 'complete'`, deployments-1)).Scan(&without); err != nil || without != 0 {
		t.Errorf("%d deployments without a status, %v", without, err)
	}
	var plan []string
	rows, err := r.db.Query(fmt.Sprintf(`EXPLAIN SELECT data->>'status' FROM events WHERE object_type = 'deployment' AND object_id::uuid = '%s' ORDER BY created_at DESC LIMIT 1`, random.UUID()))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if got := strings.Join(plan, "\n"); !strings.Contains(got, "events_deployment_idx") {
		t.Errorf("the status of a deployment does not use the index:\n%s", got)
	}
}

func TestEventRetentionSetting(t *testing.T) {
	r := newRetentionDB(t, "controller_event_retention_setting")
	repo := NewTenancyRepo(r.db)
	if days, err := repo.GetEventRetention(); err != nil || days != 90 {
		t.Fatalf("at the start: %d, %v", days, err)
	}
	for _, days := range []int{0, 1, 365} {
		if err := repo.SetEventRetention(days); err != nil {
			t.Fatal(err)
		}
		if got, err := repo.GetEventRetention(); err != nil || got != days {
			t.Errorf("%d: %d, %v", days, got, err)
		}
	}
	if err := repo.SetEventRetention(-1); err == nil {
		t.Error("-1 was stored")
	}
}
