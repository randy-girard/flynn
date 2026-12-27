package data

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestLoginLimitRepo(t *testing.T) {
	db := smallPoolDB(t, "controllertest_login_limits")
	r := NewLoginLimitRepo(db)
	left := func(key string) time.Duration {
		t.Helper()
		got, err := r.Remaining([]string{key, "never seen"})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := got["never seen"]; ok || len(got) > 1 {
			t.Fatalf("got %v", got)
		}
		return got[key]
	}
	near := func(what string, got, want time.Duration) {
		t.Helper()
		if got > want || got < want-10*time.Second {
			t.Errorf("%s: %s left, want %s", what, got, want)
		}
	}

	// Failures at the same time add up to a full bucket and no more, and do not
	// wait for each other in a circle.
	full := map[string]time.Duration{"a": 5 * time.Minute, "b": 20 * time.Minute, "c": 41 * time.Minute}
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		keys := []string{"a", "b", "c"}
		if i%2 == 1 {
			keys = []string{"c", "b", "a"}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.Extend(keys, []time.Duration{time.Minute, time.Minute, time.Minute}, []time.Duration{full[keys[0]], full[keys[1]], full[keys[2]]}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	near("a", left("a"), 5*time.Minute)
	near("b", left("b"), 20*time.Minute)
	near("c", left("c"), 40*time.Minute)

	// What has run out starts again from now.
	if err := db.Exec(`UPDATE login_limits SET until = now() - interval '1 day' WHERE key = 'a'`); err != nil {
		t.Fatal(err)
	}
	if got := left("a"); got != 0 {
		t.Errorf("an old row has %s left", got)
	}
	if err := r.Extend([]string{"a"}, []time.Duration{time.Minute}, []time.Duration{5 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	near("again", left("a"), time.Minute)

	// Keep sets the time, and writes only when much of it is gone.
	version := func() (v string) {
		if err := db.QueryRow(`SELECT xmin::text || until::text FROM login_limits WHERE key = 'known'`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	keep := func() {
		if err := r.Keep("known", 24*time.Hour); err != nil {
			t.Fatal(err)
		}
		near("known", left("known"), 24*time.Hour)
	}
	keep()
	first := version()
	keep()
	if got := version(); got != first {
		t.Errorf("written again: %s, then %s", first, got)
	}
	if err := db.Exec(`UPDATE login_limits SET until = until - interval '3 hours' WHERE key = 'known'`); err != nil {
		t.Fatal(err)
	}
	keep()

	// Sweep deletes what has run out, and does not wait for a row in use.
	for i := 0; i < 5; i++ {
		if err := db.Exec(`INSERT INTO login_limits VALUES ($1, now() - interval '1 second')`, fmt.Sprint("old-", i)); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := tx.Exec(`SELECT 1 FROM login_limits WHERE key = 'old-3' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	withDeadline(t, 10*time.Second, r.Sweep)
	var keys string
	if err := db.QueryRow(`SELECT string_agg(key, ' ' ORDER BY key) FROM login_limits`).Scan(&keys); err != nil {
		t.Fatal(err)
	}
	if keys != "a b c known old-3" {
		t.Errorf("after the sweep: %s", keys)
	}
}
