package proxy

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	router "github.com/randy-girard/flynn/router/types"
)

// A route update replaces its proxy while a request may still hold a backend
// connection. That connection goes back to the old transport's pool after
// Close, so the pool must reap idle connections on its own.
func TestHTTPTransportReapsIdleConnections(t *testing.T) {
	for _, disable := range []bool{false, true} {
		tr := newHTTPTransport(disable)
		if tr.IdleConnTimeout <= 0 || tr.IdleConnTimeout > 2*time.Minute {
			t.Fatalf("disableKeepAlives=%v: IdleConnTimeout = %s, want (0, 2m]", disable, tr.IdleConnTimeout)
		}
	}
}

func TestReverseProxyCloseClosesIdleBackendConnections(t *testing.T) {
	var mtx sync.Mutex
	open := map[net.Conn]struct{}{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		mtx.Lock()
		defer mtx.Unlock()
		switch s {
		case http.StateNew:
			open[c] = struct{}{}
		case http.StateClosed, http.StateHijacked:
			delete(open, c)
		}
	}
	srv.Start()
	defer srv.Close()
	count := func() int {
		mtx.Lock()
		defer mtx.Unlock()
		return len(open)
	}
	waitFor := func(n int) int {
		deadline := time.Now().Add(5 * time.Second)
		for count() != n && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		return count()
	}

	addr := srv.Listener.Addr().String()
	p := NewReverseProxy(ReverseProxyConfig{
		BackendListFunc: func() []*router.Backend {
			return []*router.Backend{{Service: "test", Addr: addr}}
		},
		RequestTracker: nopTracker{},
		Logger:         log15.New(),
		Service:        "test",
	})
	req := httptest.NewRequest("GET", "http://example.com/", nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := waitFor(1); got != 1 {
		t.Fatalf("open backend conns before Close = %d, want 1", got)
	}

	p.Close()
	if got := waitFor(0); got != 0 {
		t.Fatalf("open backend conns after Close = %d, want 0", got)
	}
	p.Close() // a second Close is harmless
}

// A backend that stops in the middle of an answer must not look finished to the
// client: a short download would pass for the whole file.
func TestBrokenAnswerIsBrokenForTheClient(t *testing.T) {
	for _, length := range []string{"", "20"} {
		for _, http2 := range []bool{false, true} {
			t.Run(fmt.Sprintf("length %q http2 %v", length, http2), func(t *testing.T) {
				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if length != "" {
						w.Header().Set("Content-Length", length)
					}
					_, _ = io.WriteString(w, "0123456789")
					if r.URL.Path == "/broken" {
						_ = http.NewResponseController(w).Flush()
						panic(http.ErrAbortHandler)
					}
					_, _ = io.WriteString(w, "0123456789")
				}))
				defer backend.Close()
				tracker := &countTracker{}
				p := NewReverseProxy(ReverseProxyConfig{
					BackendListFunc: func() []*router.Backend {
						return []*router.Backend{{Service: "test", Addr: strings.TrimPrefix(backend.URL, "http://")}}
					},
					RequestTracker: tracker,
					Logger:         log15.New(),
					Service:        "test",
				})
				defer p.Close()
				front := httptest.NewUnstartedServer(p)
				front.EnableHTTP2 = http2
				front.StartTLS()
				defer front.Close()
				for path, want := range map[string]string{"/whole": "01234567890123456789", "/broken": "0123456789"} {
					res, err := front.Client().Get(front.URL + path)
					if err != nil {
						t.Fatal(err)
					}
					body, err := io.ReadAll(res.Body)
					res.Body.Close()
					if string(body) != want || (err != nil) != (path == "/broken") {
						t.Errorf("%s: %d bytes, err %v", path, len(body), err)
					}
				}
				if n := tracker.running.Load(); n != 0 {
					t.Errorf("%d requests still count as running", n)
				}
			})
		}
	}
}

type countTracker struct{ running atomic.Int64 }

func (c *countTracker) TrackRequestStart(string) { c.running.Add(1) }
func (c *countTracker) TrackRequestDone(string)  { c.running.Add(-1) }

type nopTracker struct{}

func (nopTracker) TrackRequestStart(string) {}
func (nopTracker) TrackRequestDone(string)  {}

func newTestProxy(addr string) *ReverseProxy {
	return NewReverseProxy(ReverseProxyConfig{
		BackendListFunc: func() []*router.Backend {
			return []*router.Backend{{Service: "test", Addr: addr}}
		},
		RequestTracker: nopTracker{},
		Logger:         log15.New(),
		Service:        "test",
	})
}
