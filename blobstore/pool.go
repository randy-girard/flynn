package main

import (
	"fmt"
	"net/http"
	"time"

	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/status"
)

// EDGE-51: a request waits for a free database connection for up to 30
// seconds (the pool's AcquireTimeout) and then fails. When something in this
// process holds all of them for good, every request fails until the process
// ends.
const (
	// statusTimeout is less than the 2 seconds that the status app waits.
	statusTimeout = 1500 * time.Millisecond

	// poolCheckInterval is the pause between two looks for a free connection.
	poolCheckInterval = 30 * time.Second

	// poolStuckAfter is how long no connection must have been free before the
	// server stops. No request holds one while it waits for its client, but
	// large copies inside Postgres can hold all of them for minutes.
	poolStuckAfter = 10 * time.Minute
)

// serveHealth adds the status of the server to mux, and calls stuck when the server cannot get
// healthy by itself any more.
func serveHealth(mux *http.ServeMux, db *postgres.DB, every, limit time.Duration, stuck func(error)) {
	mux.Handle(status.Path, statusHandler(db, statusTimeout))
	go watchPool(db, every, limit, stuck)
}

// statusHandler is healthy when the database answers within timeout.
func statusHandler(db *postgres.DB, timeout time.Duration) status.Handler {
	return func() status.Status {
		done := make(chan error, 1)
		go func() { done <- db.Exec("SELECT 1") }()
		select {
		case err := <-done:
			if err != nil {
				return status.Unhealthy
			}
			return status.Healthy
		case <-time.After(timeout):
			return status.Unhealthy
		}
	}
}

// watchPool calls stuck, once, when no connection was free for limit. A
// database that is down is not that: its connections close and leave the pool.
func watchPool(db *postgres.DB, every, limit time.Duration, stuck func(error)) {
	var since time.Time
	for {
		time.Sleep(every)
		start := time.Now()
		err := db.Exec("SELECT 1")
		s := db.Stat()
		if err == nil || s.CurrentConnections < s.MaxConnections || s.AvailableConnections > 0 {
			since = time.Time{}
			continue
		}
		if since.IsZero() {
			since = start
		}
		if d := time.Since(since); d >= limit {
			stuck(fmt.Errorf("all %d database connections have been in use for %s, stopping so that a new process takes over", s.MaxConnections, d.Round(time.Second)))
			return
		}
	}
}
