//go:build linux

package proxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/pkg/connutil"
	router "github.com/randy-girard/flynn/router/types"
	"golang.org/x/sys/unix"
)

// vanishingListener can stop to answer like a host that is powered off: no ACK and no RST,
// for new connections and those that it has.
type vanishingListener struct {
	net.Listener
	mtx   sync.Mutex
	conns []net.Conn
}

func newVanishingListener(t *testing.T) *vanishingListener {
	l := &vanishingListener{Listener: listenSmallRcvBuf(t)}
	t.Cleanup(func() { l.Close() })
	if err := setFilter(l.Listener, 0xffffffff); errors.Is(err, unix.EPERM) {
		t.Skip("this kernel wants CAP_NET_ADMIN for a socket filter: make test-unit-root-native runs this with sudo")
	} else if err != nil {
		t.Fatal(err)
	}
	return l
}

// setFilter lets only keep bytes of each packet through to TCP on c; 0 drops it.
func setFilter(c any, keep uint32) error {
	raw, err := c.(syscall.Conn).SyscallConn()
	if err != nil {
		return nil // closed
	}
	f := []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K, K: keep}}
	raw.Control(func(fd uintptr) {
		err = unix.SetsockoptSockFprog(int(fd), unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: 1, Filter: &f[0]})
	})
	return err
}

func (l *vanishingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		c.(*net.TCPConn).SetKeepAlive(false)
		l.mtx.Lock()
		l.conns = append(l.conns, c)
		l.mtx.Unlock()
	}
	return c, err
}

// vanish drops all that arrives, before TCP sees it.
func (l *vanishingListener) vanish(t *testing.T) {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	if err := setFilter(l.Listener, 0); err != nil {
		t.Error(err)
	}
	for _, c := range l.conns {
		if err := setFilter(c, 0); err != nil {
			t.Error(err)
		}
	}
}

func setStreamDeadPeerTimeout(t *testing.T, d time.Duration) {
	old := backendStreamDeadPeerTimeout
	backendStreamDeadPeerTimeout = d
	t.Cleanup(func() { backendStreamDeadPeerTimeout = old })
}

func proxyTo(t *testing.T, disableKeepAlives bool, backends ...*router.Backend) string {
	srv := httptest.NewServer(NewReverseProxy(ReverseProxyConfig{
		BackendListFunc:   func() []*router.Backend { return append([]*router.Backend(nil), backends...) },
		RequestTracker:    nopTracker{},
		Logger:            log15.New(),
		DisableKeepAlives: disableKeepAlives,
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func do(t *testing.T, method, url, body string) (int, time.Duration) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	start := time.Now()
	res, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		t.Fatalf("%s after %v: %v", method, time.Since(start), err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode, time.Since(start)
}

// EDGE-111: until discoverd drops the backends of a host that is powered off, every request
// to one waited: for a pooled connection 5 s, for a new one 1 s.
func TestRequestsAvoidAVanishedBackend(t *testing.T) {
	for name, tc := range map[string]struct {
		pooled bool
		dead   int
		slow   int // requests that may wait
		max    time.Duration
	}{
		"pooled connection":                {pooled: true, dead: 1, slow: 1, max: 1400 * time.Millisecond},
		"new connection":                   {dead: 1, slow: 1, max: 1400 * time.Millisecond},
		"two of its host, new connections": {dead: 2, slow: 2, max: 1400 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			ok := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
			var backends []*router.Backend
			var gone []*vanishingListener
			for range tc.dead {
				l := newVanishingListener(t)
				go http.Serve(l, ok)
				gone = append(gone, l)
				backends = append(backends, &router.Backend{Addr: l.Addr().String(), JobID: "gone-" + l.Addr().String()})
			}
			for range 2 {
				alive := httptest.NewServer(ok)
				defer alive.Close()
				backends = append(backends, &router.Backend{Addr: alive.Listener.Addr().String(), JobID: "alive-1"})
			}
			url := proxyTo(t, !tc.pooled, backends...)
			for range 20 {
				do(t, "GET", url, "")
			}
			for _, l := range gone {
				l.vanish(t)
			}
			slow := 0
			for i := range 40 {
				status, took := do(t, "GET", url, "")
				if status != 200 || took > tc.max {
					t.Errorf("request %d: status %d after %v", i, status, took.Round(time.Millisecond))
				}
				if took > 500*time.Millisecond {
					slow++
				}
			}
			if slow > tc.slow {
				t.Errorf("%d requests waited for a vanished backend, want at most %d", slow, tc.slow)
			}
		})
	}
}

// A backend that may have worked on a request with a body is the only one that gets it, and
// the client hears of it in bounded time.
func TestUploadToAVanishedBackendIsNotRepeated(t *testing.T) {
	setStreamDeadPeerTimeout(t, 3*time.Second)
	for name, pause := range map[string]time.Duration{"before the upload": 0, "after it stopped to read": 2 * time.Second} {
		t.Run(name, func(t *testing.T) {
			var uploads atomic.Int32
			l := newVanishingListener(t)
			go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					uploads.Add(1)
					<-r.Context().Done()
				}
			}))
			alive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					uploads.Add(100)
				}
			}))
			defer alive.Close()
			var second atomic.Bool
			p := NewReverseProxy(ReverseProxyConfig{
				BackendListFunc: func() []*router.Backend {
					b := []*router.Backend{{Addr: l.Addr().String()}}
					if second.Load() {
						b = append(b, &router.Backend{Addr: alive.Listener.Addr().String()})
					}
					return b
				},
				RequestTracker: nopTracker{},
				Logger:         log15.New(),
			})
			// the vanishing one has less to do than the other, so it gets the upload
			p.transport.inFlightRequests[alive.Listener.Addr().String()] = 5
			srv := httptest.NewServer(p)
			defer srv.Close()
			do(t, "GET", srv.URL, "")
			second.Store(true)
			if pause == 0 {
				l.vanish(t)
			} else {
				time.AfterFunc(pause, func() { l.vanish(t) })
			}
			status, took := do(t, "POST", srv.URL, strings.Repeat("x", slowBodySize))
			if status != 503 || took < 2*time.Second+pause || took > 14*time.Second {
				t.Errorf("status %d after %v", status, took.Round(time.Millisecond))
			}
			if n := uploads.Load(); n > 1 {
				t.Errorf("another backend got the upload too (%d)", n)
			}
		})
	}
}

func TestTCPRouteToAVanishedBackendEnds(t *testing.T) {
	setStreamDeadPeerTimeout(t, 3*time.Second)
	l := newVanishingListener(t)
	go func() {
		if c, err := l.Accept(); err == nil {
			io.Copy(c, c)
		}
	}()
	front, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer front.Close()
	go func() {
		if c, err := front.Accept(); err == nil {
			newTestProxy(l.Addr().String()).ServeConn(context.Background(), connutil.CloseNotifyConn(c))
		}
	}()
	conn, err := net.Dial("tcp", front.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	conn.Write([]byte("one\n"))
	if line, err := r.ReadString('\n'); line != "one\n" {
		t.Fatalf("%q %v", line, err)
	}
	l.vanish(t)
	conn.Write([]byte("two\n"))
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	start := time.Now()
	if line, err := r.ReadString('\n'); err != io.EOF {
		t.Fatalf("got %q %v", line, err)
	}
	if took := time.Since(start); took < 2*time.Second || took > 10*time.Second {
		t.Fatalf("the connection ended after %v", took)
	}
}
