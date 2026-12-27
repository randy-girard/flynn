package pluginhttp

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// start serves h until the returned stop; ended gets the result of serve.
func start(t *testing.T, h http.HandlerFunc, drain time.Duration) (url string, stop func(), ended chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ended = make(chan error, 1)
	go func() { ended <- serve(ctx, ln, newServer(h), drain) }()
	return "http://" + ln.Addr().String(), cancel, ended
}

type answer struct {
	body string
	err  error
}

func get(url string) chan answer {
	out := make(chan answer, 1)
	go func() {
		res, err := http.Get(url)
		if err != nil {
			out <- answer{err: err}
			return
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		out <- answer{string(body), err}
	}()
	return out
}

func wait[T any](t *testing.T, what string, c chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("%s: still waits", what)
		panic("unreachable")
	}
}

// A stop of the job ended a promote or a provision in the middle (PLAT-33).
func TestAStopLetsARunningRequestEnd(t *testing.T) {
	entered, finish := make(chan bool), make(chan bool)
	url, stop, ended := start(t, func(w http.ResponseWriter, r *http.Request) {
		entered <- true
		<-finish
		if r.Context().Err() != nil {
			t.Error("the stop has cancelled the request")
		}
		_, _ = io.WriteString(w, "done")
	}, time.Minute)
	running := get(url)
	wait(t, "request", entered)
	stop()
	for { // The port takes no new request while the old one runs.
		conn, err := net.Dial("tcp", url[len("http://"):])
		if err != nil {
			break
		}
		conn.Close()
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-ended:
		t.Fatalf("the server ended before its request: %v", err)
	default:
	}
	finish <- true
	if got := wait(t, "answer", running); got.err != nil || got.body != "done" {
		t.Fatalf("%q, %v", got.body, got.err)
	}
	if err := wait(t, "server", ended); err != nil {
		t.Fatal(err)
	}
}

// The host kills a job that does not end, so one endless request may not use all of that time.
func TestAStopDoesNotWaitForEver(t *testing.T) {
	entered := make(chan bool)
	url, stop, ended := start(t, func(w http.ResponseWriter, r *http.Request) {
		entered <- true
		<-r.Context().Done()
	}, 50*time.Millisecond)
	running := get(url)
	wait(t, "request", entered)
	stop()
	if err := wait(t, "server", ended); err != nil {
		t.Fatal(err)
	}
	if got := wait(t, "answer", running); got.err == nil {
		t.Fatal("the endless request has an answer")
	}
}

func TestServeReportsAFailedListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if err := serve(context.Background(), ln, newServer(nil), time.Minute); err == nil {
		t.Fatal("no error")
	}
}

func TestServerHasTimeouts(t *testing.T) {
	srv := newServer(nil)
	// The router and the clients of Flynn keep an idle connection for 90 s. A server that
	// closes it first breaks the request that they send at that moment. For a connection that
	// had no request yet, that is ReadHeaderTimeout.
	if srv.ReadHeaderTimeout <= 90*time.Second || srv.ReadHeaderTimeout > 5*time.Minute {
		t.Errorf("ReadHeaderTimeout %s", srv.ReadHeaderTimeout)
	}
	if srv.IdleTimeout <= 90*time.Second {
		t.Errorf("IdleTimeout %s", srv.IdleTimeout)
	}
	// Event streams, dumps and uploads take as long as they take.
	if srv.ReadTimeout != 0 || srv.WriteTimeout != 0 {
		t.Errorf("ReadTimeout %s, WriteTimeout %s", srv.ReadTimeout, srv.WriteTimeout)
	}
	// flynn-host kills a job 30 s after the SIGTERM.
	if drainTimeout >= 30*time.Second || drainTimeout < 10*time.Second {
		t.Errorf("drainTimeout %s", drainTimeout)
	}
}

func TestKeyMatches(t *testing.T) {
	for _, c := range []struct {
		presented, key string
		want           bool
	}{
		{"secret", "secret", true},
		{"secret", "other", false},
		{"secre", "secret", false},
		{"", "secret", false},
		{"secret", "", false},
		{"", "", false}, // a release that lost its key is not an open API
	} {
		if got := KeyMatches(c.presented, c.key); got != c.want {
			t.Errorf("KeyMatches(%q, %q) = %v", c.presented, c.key, got)
		}
	}
}

// A loop that a stop ends in the middle loses what it had taken on (PLAT-33).
func TestAStopWaitsForTheBackground(t *testing.T) {
	for name, c := range map[string]struct {
		drain time.Duration
		ends  bool
	}{
		"it ends":     {time.Minute, true},
		"it does not": {50 * time.Millisecond, false},
	} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(context.Background())
		stopped, finish, ended := make(chan bool), make(chan bool), make(chan error, 1)
		go func() {
			ended <- serve(ctx, ln, newServer(nil), c.drain, func(ctx context.Context) {
				<-ctx.Done()
				stopped <- true
				<-finish
			})
		}()
		stop()
		wait(t, name, stopped)
		if c.ends {
			select {
			case <-ended:
				t.Errorf("%s: the server did not wait", name)
			case <-time.After(100 * time.Millisecond):
			}
			finish <- true
		}
		if err := wait(t, name, ended); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !c.ends {
			finish <- true
		}
	}
}
