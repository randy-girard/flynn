// Package pluginhttp is how the server of a plugin runs, and how it checks its key (PLAT-33).
// It needs only the standard library, so a small plugin can use it too.
package pluginhttp

import (
	"context"
	"crypto/subtle"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// drainTimeout is how long running requests and background work may go on after SIGTERM. flynn-host kills the job
// 30 s after it.
const drainTimeout = 25 * time.Second

// Run serves h on addr until SIGTERM or an interrupt, lets the running requests end, and ends
// the process. It runs each background work beside the server; the stop ends its context, and
// Run waits for it as for a request. As with log.Fatal(http.ListenAndServe(addr, h)), no deferred call of main runs:
// closing a database that a background loop uses could take until the job is killed.
func Run(addr string, h http.Handler, background ...func(context.Context)) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	context.AfterFunc(ctx, stop) // A second signal ends the process at once.
	if err := serve(ctx, ln, newServer(h), drainTimeout, background...); err != nil {
		log.Fatal(err)
	}
	os.Exit(0)
}

// newServer has no limit for a whole request: event streams, dumps and uploads take as long as
// they take.
func newServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler: h,
		// Longer than the 90 s of the router and of Flynn's clients: a server that closes an
		// idle connection first breaks the request that is sent at that moment. A connection
		// can be idle before its first request too, and then the first limit counts.
		ReadHeaderTimeout: 2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
}

func serve(ctx context.Context, ln net.Listener, srv *http.Server, drain time.Duration, background ...func(context.Context)) error {
	var running sync.WaitGroup
	for _, work := range background {
		running.Add(1)
		go func() {
			defer running.Done()
			work(ctx)
		}()
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	end, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	if err := srv.Shutdown(end); err != nil {
		log.Printf("requests still ran %s after the stop: %v", drain, err)
		srv.Close()
	}
	worked := make(chan struct{})
	go func() {
		running.Wait()
		close(worked)
	}()
	select {
	case <-worked:
	case <-end.Done():
		log.Printf("background work still ran %s after the stop", drain)
	}
	return nil
}

// KeyMatches reports whether presented is key, in constant time. An empty key matches nothing:
// a release that lost its key is not an open API.
func KeyMatches(presented, key string) bool {
	return key != "" && subtle.ConstantTimeCompare([]byte(presented), []byte(key)) == 1
}

// maxBody is far more than a request to a plugin has, dumps and uploads aside.
const maxBody = 1 << 20

// LimitBody lets the handler of r read at most 1 MiB of its body. More is an error.
func LimitBody(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
}
