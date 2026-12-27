package data

import (
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
)

// CORE-28-F2: each controller process held a place for its own one-offs only, so two of
// them could give the last one away twice.
func TestOneOffHoldsAreSharedByAllControllers(t *testing.T) {
	db := smallPoolDB(t, "controllertest_one_off_hold")
	procs := []*TenancyRepo{NewTenancyRepo(db), NewTenancyRepo(secondPool(t, "controllertest_one_off_hold"))}
	full := errors.New("full")
	atMost := func(n int) func([]OneOffJob) error {
		return func(active []OneOffJob) error {
			if len(active) >= n {
				return full
			}
			return nil
		}
	}
	active := func(account string) string {
		t.Helper()
		jobs, err := procs[1].ActiveOneOffs(account)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, j := range jobs {
			if j.MemoryMB != 7 {
				t.Errorf("got %v", j)
			}
			ids = append(ids, j.UUID)
		}
		sort.Strings(ids)
		return strings.Join(ids, " ")
	}

	// More requests than connections, on two pools.
	const requests, limit = 60, 5
	type result struct {
		id  string
		err error
	}
	results := make(chan result, requests)
	for i := 0; i < requests; i++ {
		go func() {
			id := random.UUID()
			results <- result{id, procs[i%2].HoldOneOff("org:a", OneOffJob{id, 7}, time.Minute, atMost(limit))}
		}()
	}
	var held []string
	for i := 0; i < requests; i++ {
		switch r := <-results; r.err {
		case nil:
			held = append(held, r.id)
		case full:
		default:
			t.Fatal(r.err)
		}
	}
	sort.Strings(held)
	if got := active("org:a"); len(held) != limit || got != strings.Join(held, " ") {
		t.Fatalf("held %v, active %s", held, got)
	}
	if got := active("org:b"); got != "" {
		t.Fatalf("another account has %s", got)
	}
	if err := procs[0].HoldOneOff("org:b", OneOffJob{random.UUID(), 7}, time.Minute, atMost(1)); err != nil {
		t.Fatal(err)
	}

	// Once the job has a row, only the row counts, also when it says that the job is down.
	app := &ct.App{Name: "n28-" + random.String(8), OwnerAccount: "org:a"}
	if err := NewAppRepo(db, "", NewRouteRepo(db)).Add(app); err != nil {
		t.Fatal(err)
	}
	release := &ct.Release{AppID: app.ID, Processes: map[string]ct.ProcessType{}}
	if err := NewReleaseRepo(db, nil, nil).Add(release); err != nil {
		t.Fatal(err)
	}
	for id, state := range map[string]string{held[0]: "up", held[1]: "down"} {
		if err := db.Exec(`INSERT INTO job_cache (cluster_id, job_id, app_id, release_id, state, meta) VALUES ($1, $2, $3, $4, $5, jsonb_build_object($6::text, '7'))`,
			"h-"+id, id, app.ID, release.ID, state, ct.JobMetaOneOffMemoryMB); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := active("org:a"), strings.Join(append(held[:1:1], held[2:]...), " "); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}

	// It ends when the job did not start, and after its time.
	if err := procs[1].DropOneOffHold(held[2]); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE one_off_holds SET expires_at = now() - interval '1 second' WHERE job_id = $1", held[3]); err != nil {
		t.Fatal(err)
	}
	if got, want := active("org:a"), held[0]+" "+held[4]; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	next := random.UUID()
	if err := procs[0].HoldOneOff("org:b", OneOffJob{next, 7}, time.Minute, atMost(2)); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRow("SELECT count(*)::int FROM one_off_holds WHERE job_id = $1", held[3]).Scan(&left); err != nil || left != 0 {
		t.Fatalf("the old hold is still there: %d %v", left, err)
	}
	if err := db.QueryRow("SELECT count(*)::int FROM one_off_holds WHERE job_id = $1 AND expires_at BETWEEN now() + interval '50 seconds' AND now() + interval '60 seconds'", next).Scan(&left); err != nil || left != 1 {
		t.Fatalf("the hold does not end in a minute: %d %v", left, err)
	}
}

func secondPool(t *testing.T, name string) *postgres.DB {
	t.Helper()
	cfg, err := pgtestutils.ConnConfigForDatabase(name)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: cfg, MaxConnections: 4, AcquireTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return postgres.New(pool, nil)
}
