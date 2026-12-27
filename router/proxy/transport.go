package proxy

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/pkg/random"
	router "github.com/randy-girard/flynn/router/types"
	"golang.org/x/crypto/nacl/secretbox"
)

type backendDialer interface {
	Dial(network, addr string) (c net.Conn, err error)
}

var (
	errNoBackends = errors.New("router: no backends available")
	errCanceled   = errors.New("router: backend connection canceled")

	dialer backendDialer = &net.Dialer{
		Timeout: 1 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     5 * time.Second,
			Interval: 5 * time.Second,
			Count:    3,
		},
		Control: setTCPUserTimeout(backendDeadPeerTimeout),
	}
)

// backendDeadPeerTimeout bounds how long a backend connection survives after
// the backend's host disappears without sending a RST (VM crash, network
// loss) while a request without a body is in flight. Without it a request on
// such a connection hangs until the client gives up instead of failing over
// to another backend. Idle connections are covered by the keepalive above.
const backendDeadPeerTimeout = 5 * time.Second

// backendStreamDeadPeerTimeout replaces backendDeadPeerTimeout while a
// request body, a TCP route or an upgraded connection is in flight. Linux
// applies TCP_USER_TIMEOUT to a receive window that stays closed even when
// the backend answers every zero-window probe, so this is also how long a
// live backend may stop reading (tarreceive waiting for an upload slot, a
// blobstore PUT waiting on its store, git indexing a pack). With 5 s such
// uploads failed with a plain 503 (EDGE-100). It is longer than the backends'
// own waits (tarreceive's 30 s slot wait, the 60 s upload idle timeout).
var backendStreamDeadPeerTimeout = 2 * time.Minute

// earlyAnswerWait is how long a client may send nothing of the rest of its body after the
// backend answered without it (a refused upload). Then the client gets the answer and its
// connection is closed (EDGE-105).
var earlyAnswerWait = 5 * time.Second

// backendUserTimeout is the TCP_USER_TIMEOUT for a backend connection that
// carries req.
func backendUserTimeout(req *http.Request) time.Duration {
	if req.ContentLength != 0 || len(req.TransferEncoding) > 0 {
		return backendStreamDeadPeerTimeout
	}
	return backendDeadPeerTimeout
}

// maxBackendAttempts is the maximum number of backends to attempt to proxy
// a given request to
const maxBackendAttempts = 4

// BackendListFunc returns a slice of backends
type BackendListFunc func() []*router.Backend

func newHTTPTransport(disableKeepAlives bool) *http.Transport {
	return &http.Transport{
		Dial: customDial,
		// The response header timeout is currently set pretty high because
		// gitreceive doesn't send headers until it is done unpacking the repo,
		// it should be lowered after this is fixed.
		ResponseHeaderTimeout: 10 * time.Minute,
		TLSHandshakeTimeout:   10 * time.Second, // unused, but safer to leave default in place
		DisableKeepAlives:     disableKeepAlives,
		// A route update replaces the proxy and closes the old transport's
		// idle connections. A request still running then returns its
		// connection to the old pool, so the pool must reap it by itself.
		IdleConnTimeout: idleConnTimeout,
	}
}

// idleConnTimeout is how long a pooled backend connection may stay idle.
const idleConnTimeout = 90 * time.Second

type transport struct {
	*http.Transport

	getBackends BackendListFunc

	stickyCookieKey   *[32]byte
	useStickySessions bool

	inFlightMtx      sync.Mutex
	inFlightRequests map[string]int64
}

func (t *transport) trackRequestStart(backend *router.Backend) {
	t.inFlightMtx.Lock()
	t.inFlightRequests[backend.Addr]++
	t.inFlightMtx.Unlock()
}

func (t *transport) trackRequestEnd(backend *router.Backend) {
	t.inFlightMtx.Lock()
	t.inFlightRequests[backend.Addr]--
	if t.inFlightRequests[backend.Addr] == 0 {
		delete(t.inFlightRequests, backend.Addr)
	}
	t.inFlightMtx.Unlock()
}

// eachBackend iterates through the given backends and calls the given
// function, returning early if the function returns nil or if the error
// returned is not retryable, iterating through no more than
// maxBackendAttempts.
//
// If stickyBackend matches one of the backends then that backend will be tried
// first.
//
// On each iteration, two random backends are picked and the one with the least
// load is tried, thus implementing the "power of two random choices"
// algorithm.
func (t *transport) eachBackend(stickyBackend string, backends []*router.Backend, l log15.Logger, f func(*router.Backend) error) error {
	// check we have some backends
	if len(backends) == 0 {
		return errNoBackends
	}

	attempt := 0

	// try tries calling f with the backend at the given index, returning
	// the resulting error and whether or not the request can be retried
	try := func(index int) (error, bool) {
		backend := backends[index]
		t.trackRequestStart(backend)
		err := f(backend)
		if err == nil {
			return nil, false
		}
		t.trackRequestEnd(backend)
		switch err.(type) {
		case dialErr:
			l.Error("retriable dial error", "job.id", backend.JobID, "addr", backend.Addr, "err", err, "attempt", attempt)
		case reusedConnErr:
			l.Error("retriable error on reused connection", "job.id", backend.JobID, "addr", backend.Addr, "err", err, "attempt", attempt)
		default:
			l.Error("unretriable request error", "status", httpErrStatus(err), "job.id", backend.JobID, "addr", backend.Addr, "err", err, "attempt", attempt)
			return err, false
		}
		// remove the backend now that we've tried it
		backends = append(backends[:index], backends[index+1:]...)
		attempt++
		return err, attempt < maxBackendAttempts
	}

	// prioritise the sticky backend if it exists
	if stickyBackend != "" {
		for index, backend := range backends {
			if backend.Addr == stickyBackend {
				if err, shouldRetry := try(index); err == nil || !shouldRetry {
					return err
				}
				break
			}
		}
	}

	// keep picking two random backends and trying the one with the least
	// number of in flight requests
	for len(backends) > 0 {
		// if there is only one backend, try it and return
		if len(backends) == 1 {
			err, _ := try(0)
			return err
		}

		// pick two distinct random backends
		n1 := random.Math.Intn(len(backends))
		n2 := random.Math.Intn(len(backends))
		if n2 == n1 {
			n2 = (n2 + 1) % len(backends)
		}

		// determine which one has the least number of in flight
		// requests
		t.inFlightMtx.Lock()
		load1 := t.inFlightRequests[backends[n1].Addr]
		load2 := t.inFlightRequests[backends[n2].Addr]
		t.inFlightMtx.Unlock()
		index := n1
		if load1 > load2 {
			index = n2
		}

		// try the chosen backend
		if err, shouldRetry := try(index); err == nil || !shouldRetry {
			return err
		}
	}
	l.Error("request failed", "status", "503", "num_backends", len(backends))
	return errNoBackends
}

func (t *transport) getOrderedBackends(stickyBackend string) []*router.Backend {
	backends := t.getBackends()
	shuffleBackends(backends)

	if stickyBackend != "" {
		swapToFront(backends, stickyBackend)
	}
	return backends
}

func (t *transport) getStickyBackend(req *http.Request) string {
	if t.useStickySessions {
		return getStickyCookieBackend(req, *t.stickyCookieKey)
	}
	return ""
}

func (t *transport) setStickyBackend(res *http.Response, originalStickyBackend string) {
	if !t.useStickySessions {
		return
	}
	if backend := res.Request.URL.Host; backend != originalStickyBackend {
		setStickyCookieBackend(res, backend, *t.stickyCookieKey)
	}
}

// RoundTrip gives req to a backend. rw is where its answer goes: the caller must close the
// body of the answer.
func (t *transport) RoundTrip(rw http.ResponseWriter, req *http.Request, l log15.Logger) (*http.Response, *RequestTrace, error) {
	body := &requestBody{ReadCloser: req.Body, answered: make(chan struct{})}
	req = body.keepAnswer(req)
	if req.ContentLength == 0 && len(req.TransferEncoding) == 0 {
		body.ended.Store(true)
	}
	req.Body = body
	defer body.stop(rw)

	// trace the request timings (do not use the trace before the request
	// has been RoundTripped)
	req, trace := traceRequest(req, backendUserTimeout(req), l)

	rt := req.Context().Value(ctxKeyRequestTracker).(RequestTracker)
	stickyBackend := t.getStickyBackend(req)
	backends := t.getBackends()

	var res *http.Response
	err := t.eachBackend(stickyBackend, backends, l, func(backend *router.Backend) (err error) {
		req.URL.Host = backend.Addr
		rt.TrackRequestStart(backend.Addr)
		res, err = t.Transport.RoundTrip(req)
		if err == nil {
			trace.Finalize(backend)
			t.setStickyBackend(res, stickyBackend)
			return
		}
		rt.TrackRequestDone(backend.Addr)
		if _, ok := err.(dialErr); !ok && trace.reusedWithoutResponse() && replayable(req) && req.Context().Err() == nil {
			err = reusedConnErr{err}
		}
		return
	})
	if err == nil {
		res.Body = &answerBody{ReadCloser: res.Body, body: body}
		return res, trace, nil
	}
	body.release()
	return nil, nil, err
}

// replayable reports whether req can safely be sent to another backend after
// it may already have reached one.
func replayable(req *http.Request) bool {
	switch req.Method {
	case "GET", "HEAD", "OPTIONS", "TRACE":
		return req.ContentLength == 0 && len(req.TransferEncoding) == 0
	}
	return false
}

func (t *transport) Connect(ctx context.Context, l log15.Logger) (net.Conn, error) {
	backends := t.getOrderedBackends("")
	conn, backend, err := dialTCP(ctx, l, backends)
	if err != nil {
		l.Error("connection failed", "err", err, "num_backends", len(backends), "job.id", backend.JobID, "addr", backend.Addr)
	}
	return conn, err
}

func (t *transport) UpgradeHTTP(req *http.Request, l log15.Logger) (*http.Response, net.Conn, error) {
	stickyBackend := t.getStickyBackend(req)
	backends := t.getOrderedBackends(stickyBackend)
	upconn, backend, err := dialTCP(context.Background(), l, backends)
	if err != nil {
		l.Error("dial failed", "status", "503", "num_backends", len(backends))
		return nil, nil, err
	}
	conn := &streamConn{bufio.NewReader(upconn), upconn}
	req.URL.Host = backend.Addr

	if err := req.Write(conn); err != nil {
		conn.Close()
		l.Error("error writing request", "err", err, "job.id", backend.JobID, "addr", backend.Addr)
		return nil, nil, err
	}
	res, err := http.ReadResponse(conn.Reader, req)
	if err != nil {
		conn.Close()
		l.Error("error reading response", "err", err, "job.id", backend.JobID, "addr", backend.Addr)
		return nil, nil, err
	}
	t.setStickyBackend(res, stickyBackend)
	return res, conn, nil
}

func dialTCP(ctx context.Context, l log15.Logger, backends []*router.Backend) (net.Conn, *router.Backend, error) {
	donec := ctx.Done()
	for i, backend := range backends {
		select {
		case <-donec:
			return nil, nil, errCanceled
		default:
		}
		conn, err := dialer.Dial("tcp", backend.Addr)
		if err == nil {
			// a stream: either side may stop reading for a while
			if err := setConnUserTimeout(conn, backendStreamDeadPeerTimeout); err != nil {
				l.Error("error setting backend TCP user timeout", "job.id", backend.JobID, "addr", backend.Addr, "err", err)
			}
			return conn, backend, nil
		}
		l.Error("retriable dial error", "job.id", backend.JobID, "addr", backend.Addr, "err", err, "attempt", i)
	}
	return nil, nil, errNoBackends
}

func customDial(network, addr string) (net.Conn, error) {
	conn, err := dialer.Dial(network, addr)
	if err != nil {
		return nil, dialErr{err}
	}
	if c, ok := conn.(*net.TCPConn); ok {
		backendConns.Add(1)
		conn = &countedConn{TCPConn: c}
	}
	return conn, nil
}

var backendConns atomic.Int64

// BackendConnections returns how many connections the HTTP routes hold to backends, in use
// or idle. Upgraded connections and TCP routes are not counted.
func BackendConnections() int64 {
	return backendConns.Load()
}

type countedConn struct {
	*net.TCPConn
	closed atomic.Bool
}

func (c *countedConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		backendConns.Add(-1)
	}
	return c.TCPConn.Close()
}

type dialErr struct {
	error
}

// reusedConnErr is a failure on a pooled backend connection before any
// response arrived, for a request that is safe to replay.
type reusedConnErr struct {
	error
}

// requestBody is the client's body for http.Transport.
type requestBody struct {
	io.ReadCloser
	ended    atomic.Bool // the client has sent all of it
	stopped  atomic.Bool
	cut      atomic.Bool // it has not, and nobody waits for the rest
	answered chan struct{}
	cancel   context.CancelFunc
	once     sync.Once
}

// keepAnswer gives req a context that ends with the client, but not with the limit of stop:
// net/http takes a client that it cannot read for one that is gone, and the answer would end.
func (b *requestBody) keepAnswer(req *http.Request) *http.Request {
	client := req.Context()
	ctx, cancel := context.WithCancel(context.WithoutCancel(client))
	unhook := context.AfterFunc(client, func() {
		if !b.cut.Load() {
			cancel()
		}
	})
	b.cancel = func() { unhook(); cancel() }
	return req.WithContext(ctx)
}

func (b *requestBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	switch {
	case err == io.EOF:
		b.ended.Store(true)
	case err != nil && b.stopped.Load():
		// http.Transport closes the backend's connection when the body fails, and the
		// answer can still be on it.
		<-b.answered
	}
	return n, err
}

// Close does nothing: http.Transport closes the body on a failed dial, issue #875.
func (b *requestBody) Close() error {
	return nil
}

// stop ends the copy of the body to the backend. It waits for the read that runs, and
// drops a rest that is small, so that the client's connection can be used again.
func (b *requestBody) stop(rw http.ResponseWriter) {
	b.stopped.Store(true)
	if b.ReadCloser == nil {
		return
	}
	if b.ended.Load() {
		b.ReadCloser.Close()
		return
	}
	// net/http reads the client for the whole time of an answer, so the limit goes again.
	client := http.NewResponseController(rw)
	b.cut.Store(true)
	client.SetReadDeadline(time.Now().Add(earlyAnswerWait))
	b.ReadCloser.Close()
	client.SetReadDeadline(time.Time{})
	b.cut.Store(!b.ended.Load())
}

// release ends the request: http.Transport can see that the body was cut.
func (b *requestBody) release() {
	b.once.Do(func() {
		close(b.answered)
		b.cancel()
	})
}

type answerBody struct {
	io.ReadCloser
	body *requestBody
}

func (a *answerBody) Close() error {
	defer a.body.release()
	return a.ReadCloser.Close()
}

func shuffleBackends(backends []*router.Backend) {
	for i := len(backends) - 1; i > 0; i-- {
		j := random.Math.Intn(i + 1)
		backends[i], backends[j] = backends[j], backends[i]
	}
}

func swapToFront(backends []*router.Backend, addr string) {
	for i, backend := range backends {
		if backend.Addr == addr {
			backends[0], backends[i] = backends[i], backends[0]
			return
		}
	}
}

func getStickyCookieBackend(req *http.Request, cookieKey [32]byte) string {
	cookie, err := req.Cookie(StickyCookieName)
	if err != nil {
		return ""
	}

	data, err := base64.StdEncoding.DecodeString(cookie.Value)
	if err != nil {
		return ""
	}
	return string(decrypt(data, cookieKey))
}

// setStickyCookieBackend pins the client to backend. The cookie is HttpOnly
// (page script has no use for it) and SameSite=Lax (a top-level navigation
// from another site keeps its session, cross-site subrequests do not carry
// it). It is Secure only when the request reached the router over TLS: the
// router's fwdProtoHandler overwrites X-Forwarded-Proto with the listener's
// own scheme, so a client on plain HTTP cannot claim https, and a plain-HTTP
// route keeps a cookie its browser will send back. Name, Path and the
// encrypted value are unchanged, so cookies set by older routers still pin.
func setStickyCookieBackend(res *http.Response, backend string, cookieKey [32]byte) {
	cookie := http.Cookie{
		Name:     StickyCookieName,
		Value:    base64.StdEncoding.EncodeToString(encrypt([]byte(backend), cookieKey)),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   res.Request != nil && res.Request.Header.Get("X-Forwarded-Proto") == "https",
	}
	res.Header.Add("Set-Cookie", cookie.String())
}

func encrypt(data []byte, key [32]byte) []byte {
	var nonce [24]byte
	_, err := io.ReadFull(rand.Reader, nonce[:])
	if err != nil {
		panic(err)
	}

	out := make([]byte, len(nonce), len(nonce)+len(data)+secretbox.Overhead)
	copy(out, nonce[:])
	return secretbox.Seal(out, data, &nonce, &key)
}

func decrypt(data []byte, key [32]byte) []byte {
	var nonce [24]byte
	if len(data) < len(nonce) {
		return nil
	}
	copy(nonce[:], data)
	res, ok := secretbox.Open(nil, data[len(nonce):], &nonce, &key)
	if !ok {
		return nil
	}
	return res
}

type RequestTrace struct {
	Backend        *router.Backend
	mtx            sync.Mutex
	final          bool
	ReusedConn     bool
	WasIdleConn    bool
	ConnectStart   time.Time
	ConnectDone    time.Time
	HeadersWritten time.Time
	BodyWritten    time.Time
	FirstByte      time.Time
}

// Finalize safely finalizes the trace for read access.
func (r *RequestTrace) Finalize(backend *router.Backend) {
	r.mtx.Lock()
	r.final = true
	r.Backend = backend
	r.mtx.Unlock()
}

// reusedWithoutResponse reports whether the last attempt used a pooled
// connection and received no response bytes.
func (r *RequestTrace) reusedWithoutResponse() bool {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	return r.ReusedConn && r.FirstByte.IsZero()
}

// traceRequest sets up request tracing and returns the modified
// request. It also sets userTimeout as the TCP_USER_TIMEOUT of every backend
// connection the request gets, new or pooled, before the request is written.
func traceRequest(req *http.Request, userTimeout time.Duration, l log15.Logger) (*http.Request, *RequestTrace) {
	trace := &RequestTrace{}
	ct := &httptrace.ClientTrace{
		GetConn: func(hostPort string) {
			trace.mtx.Lock()
			defer trace.mtx.Unlock()
			if trace.final {
				return
			}
			trace.ConnectStart = time.Now()
		},
		GotConn: func(info httptrace.GotConnInfo) {
			if err := setConnUserTimeout(info.Conn, userTimeout); err != nil {
				l.Error("error setting backend TCP user timeout", "err", err)
			}
			trace.mtx.Lock()
			defer trace.mtx.Unlock()
			if trace.final {
				return
			}
			trace.ConnectDone = time.Now()
			trace.ReusedConn = info.Reused
			trace.WasIdleConn = info.WasIdle
		},
		WroteHeaders: func() {
			trace.mtx.Lock()
			defer trace.mtx.Unlock()
			if trace.final {
				return
			}
			trace.HeadersWritten = time.Now()
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			trace.mtx.Lock()
			defer trace.mtx.Unlock()
			if trace.final {
				return
			}
			trace.BodyWritten = time.Now()
		},
		GotFirstResponseByte: func() {
			trace.mtx.Lock()
			defer trace.mtx.Unlock()
			if trace.final {
				return
			}
			trace.FirstByte = time.Now()
		},
	}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), ct))
	return req, trace
}
