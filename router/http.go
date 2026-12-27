package main

import (
	"crypto/tls"
	"errors"
	"log"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/randy-girard/flynn/discoverd/cache"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/stream"
	"github.com/randy-girard/flynn/pkg/tlsconfig"
	"github.com/randy-girard/flynn/router/proxy"
	"github.com/randy-girard/flynn/router/proxyproto"
	router "github.com/randy-girard/flynn/router/types"
	"golang.org/x/net/context"
	"golang.org/x/net/http2"
)

type HTTPListener struct {
	Watcher

	Addrs    []string
	TLSAddrs []string

	LegacyTLSVersions bool

	defaultPorts []int

	mtx      sync.RWMutex
	domains  map[string]*node
	routes   map[string]*httpRoute
	services map[string]*service

	discoverd DiscoverdClient
	syncer    *Syncer
	wm        *WatchManager
	stopSync  func()

	listeners     []net.Listener
	tlsListeners  []net.Listener
	closed        bool
	cookieKey     *[32]byte
	keypair       tls.Certificate
	proxyProtocol bool

	error503Page *error503Page

	// caps is the per-app in-flight HTTP limit for this process. The request
	// path must not take mtx to touch it.
	caps *httpConcurrency

	preSync  func()
	postSync func(<-chan struct{})

	// ACME challenge service for automatic TLS certificates, and the
	// user/build overlay IP services whose instances it must never use.
	acmeService *cache.ServiceCache
	acmeDeny    []*cache.ServiceCache
	// acmeTimeout bounds each responder attempt and the wait for the
	// watches to start; acmeRetryDelay is how long a failed start is
	// remembered. Zero means the defaults.
	acmeTimeout    time.Duration
	acmeRetryDelay time.Duration
	// acmeStarting is the in-flight watch start; acmeFailErr and
	// acmeFailedUntil remember a failed one. Guarded by mtx.
	acmeStarting    *acmeStart
	acmeFailErr     error
	acmeFailedUntil time.Time
	acmeClient      *http.Client
}

type DiscoverdClient interface {
	Service(string) discoverd.Service
	AddService(string, *discoverd.ServiceConfig) error
}

func (s *HTTPListener) Close() error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.closed {
		return nil
	}
	s.stopSync()
	for _, service := range s.services {
		service.sc.Close()
	}
	if s.acmeService != nil {
		s.acmeService.Close()
	}
	for _, sc := range s.acmeDeny {
		sc.Close()
	}
	if s.acmeClient != nil {
		s.acmeClient.CloseIdleConnections()
	}
	for _, listener := range s.listeners {
		listener.Close()
	}
	for _, listener := range s.tlsListeners {
		listener.Close()
	}
	s.closed = true
	return nil
}

func (s *HTTPListener) Start() error {
	ctx := context.Background() // TODO(benburkert): make this an argument
	ctx, s.stopSync = context.WithCancel(ctx)

	if s.Watcher != nil {
		return errors.New("router: http listener already started")
	}
	if s.wm == nil {
		s.wm = NewWatchManager()
	}
	s.Watcher = s.wm

	if s.syncer == nil {
		return errors.New("router: http listener missing syncer")
	}

	s.routes = make(map[string]*httpRoute)
	s.domains = make(map[string]*node)
	s.services = make(map[string]*service)
	s.caps = newHTTPConcurrency()

	if s.cookieKey == nil {
		s.cookieKey = &[32]byte{}
	}

	// The ACME challenge watches start on the first challenge request.
	s.acmeClient = newACMEClient(s.acmeTimeoutValue())

	if err := s.startSync(ctx); err != nil {
		s.Close()
		return err
	}

	if err := s.startListen(); err != nil {
		s.Close()
		return err
	}

	return nil
}

func (s *HTTPListener) startSync(ctx context.Context) error {
	errc := make(chan error)
	startc := s.doSync(ctx, errc)

	select {
	case err := <-errc:
		return err
	case <-startc:
		go s.runSync(ctx, errc)
		return nil
	}
}

func (s *HTTPListener) runSync(ctx context.Context, errc chan error) {
	err := <-errc

	for {
		if err == nil {
			return
		}
		log.Printf("router: sync error: %s", err)

		time.Sleep(2 * time.Second)

		if s.preSync != nil {
			s.preSync()
		}

		startc := s.doSync(ctx, errc)

		if s.postSync != nil {
			s.postSync(startc)
		}

		err = <-errc
	}
}

func (s *HTTPListener) doSync(ctx context.Context, errc chan<- error) <-chan struct{} {
	startc := make(chan struct{})

	go func() { errc <- s.syncer.Sync(ctx, &httpSyncHandler{l: s}, startc) }()

	return startc
}

func (s *HTTPListener) startListen() error {
	if err := s.listenAndServe(); err != nil {
		s.Close()
		return err
	}
	s.Addrs = make([]string, len(s.listeners))
	for i, listener := range s.listeners {
		s.Addrs[i] = listener.Addr().String()
	}

	if err := s.listenAndServeTLS(); err != nil {
		s.Close()
		return err
	}
	s.TLSAddrs = make([]string, len(s.tlsListeners))
	for i, listener := range s.tlsListeners {
		s.TLSAddrs[i] = listener.Addr().String()
	}

	return nil
}

var ErrClosed = errors.New("router: listener has been closed")

type httpSyncHandler struct {
	l *HTTPListener
}

func (h *httpSyncHandler) Current() map[string]struct{} {
	h.l.mtx.RLock()
	defer h.l.mtx.RUnlock()
	ids := make(map[string]struct{}, len(h.l.routes))
	for id := range h.l.routes {
		ids[id] = struct{}{}
	}
	return ids
}

func (h *httpSyncHandler) Set(data *router.Route) error {
	route := data.HTTPRoute()
	r := &httpRoute{HTTPRoute: route}
	cert := r.Certificate

	if cert != nil && cert.Cert != "" && cert.Key != "" {
		kp, err := tls.X509KeyPair([]byte(cert.Cert), []byte(cert.Key))
		if err != nil {
			return err
		}
		r.keypair = &kp
		r.Certificate = nil
	}

	var service *service
	for {
		// cache.New waits for discoverd EventKindCurrent. Do that without
		// the listener mutex or route "set" watchers time out under load.
		svc, err := bindListenerService(&h.l.mtx, &h.l.closed, h.l.services, h.l.wm, h.l.discoverd, r.Service, r.DrainBackends)
		if err != nil {
			return err
		}
		if svc == nil {
			return nil
		}
		h.l.mtx.Lock()
		if h.l.closed {
			h.l.mtx.Unlock()
			return nil
		}
		if !svc.closed {
			service = svc
			break
		}
		// the last route using it went while the lock was not held
		h.l.mtx.Unlock()
	}
	defer h.l.mtx.Unlock()
	service.refs++
	var bf proxy.BackendListFunc
	if r.Leader {
		bf = backendFunc(r.Service, service.sc.Leader)
	} else {
		bf = backendFunc(r.Service, service.sc.Instances)
	}
	r.rp = proxy.NewReverseProxy(proxy.ReverseProxyConfig{
		BackendListFunc:   bf,
		StickyKey:         h.l.cookieKey,
		Sticky:            r.Sticky,
		DisableKeepAlives: r.DisableKeepAlives,
		RequestTracker:    service,
		Logger:            logger.New("service", r.Service),
		Service:           r.Service,
	})
	r.rp.Error503Page = h.l.error503Page.Get
	r.service = service
	r.caps = h.l.caps
	if h.l.caps != nil {
		h.l.caps.setRoute(data.ID, r.ParentRef, r.MaxConcurrentRequests)
	}

	// An update (an edit, a certificate renewal, or every route again after
	// a resync) replaces the route with this id. The old one is unlinked
	// from a domain or path it no longer serves, and its service reference
	// and backend connections are dropped, or each Set leaks one of each.
	existing := h.l.routes[data.ID]
	domain := httpRouteDomainKey(r)

	h.l.routes[data.ID] = r
	if data.Path == "/" {
		if tree, ok := h.l.domains[domain]; ok {
			tree.backend = r
		} else {
			h.l.domains[domain] = NewTree(r)
		}
	} else {
		if tree, ok := h.l.domains[domain]; ok {
			tree.Insert(r.Path, r)
		} else {
			logger.Error("Failed insert of path based route, consistency violation.")
		}
	}

	if existing != nil {
		// unlink after the insert, so a root route that becomes a path
		// route on the same domain keeps the domain's tree
		if httpRouteDomainKey(existing) != domain || existing.Path != r.Path {
			h.l.unlinkRouteLocked(existing)
		}
		h.l.releaseService(existing.service)
		existing.rp.Close()
	}

	h.l.wm.Send(&router.Event{Event: router.EventTypeRouteSet, ID: domain, Route: r.ToRoute()})
	return nil
}

func (h *httpSyncHandler) Remove(id string) error {
	h.l.mtx.Lock()
	defer h.l.mtx.Unlock()
	if h.l.closed {
		return nil
	}
	r, ok := h.l.routes[id]
	if !ok {
		return ErrNotFound
	}

	h.l.releaseService(r.service)
	r.rp.Close()

	if h.l.caps != nil {
		h.l.caps.removeRoute(id)
	}
	delete(h.l.routes, id)
	h.l.unlinkRouteLocked(r)
	h.l.wm.Send(&router.Event{Event: router.EventTypeRouteRemove, ID: id, Route: r.ToRoute()})
	return nil
}

// httpRouteDomainKey is the s.domains key for r. Set and Remove must agree,
// and domains are matched case-insensitively.
func httpRouteDomainKey(r *httpRoute) string {
	return net.JoinHostPort(strings.ToLower(r.Domain), strconv.Itoa(r.Port))
}

// unlinkRouteLocked removes r from the domain tree if it is still the route
// serving its domain and path. The tree stays while any other route (a root
// or a path) uses it, so removing or moving the root route does not strand
// the path routes. The caller holds s.mtx.
func (s *HTTPListener) unlinkRouteLocked(r *httpRoute) {
	domain := httpRouteDomainKey(r)
	tree, ok := s.domains[domain]
	if !ok {
		return
	}
	if r.Path == "/" {
		if tree.backend == r {
			tree.backend = nil
		}
	} else if tree.Lookup(r.Path) == r {
		tree.Remove(r.Path)
	}
	if tree.backend == nil && len(tree.children) == 0 {
		delete(s.domains, domain)
	}
}

// releaseService drops one route's reference to svc and closes it when no
// route uses it any more. The caller holds s.mtx.
func (s *HTTPListener) releaseService(svc *service) {
	if svc == nil {
		return
	}
	svc.refs--
	if svc.refs <= 0 {
		svc.Close()
		if s.services[svc.name] == svc {
			delete(s.services, svc.name)
		}
	}
}

const (
	httpIdleTimeout   = 5 * time.Minute
	httpHeaderTimeout = 1 * time.Minute
)

func (s *HTTPListener) listenAndServe() error {
	for _, listener := range s.listeners {
		listener.Close()
	}
	s.listeners = nil
	for _, addr := range s.Addrs {
		listener, err := listenFunc("tcp4", addr)
		if err != nil {
			return listenErr{addr, err}
		}
		if s.proxyProtocol {
			listener = proxyproto.Listener{Listener: listener}
		}
		s.listeners = append(s.listeners, listener)

		server := &http.Server{
			Addr: listener.Addr().String(),
			Handler: fwdProtoHandler{
				Handler: s,
				Proto:   "http",
				Port:    mustPortFromAddr(listener.Addr().String()),
			},
			IdleTimeout:       httpIdleTimeout,
			ReadHeaderTimeout: httpHeaderTimeout,
		}

		// TODO: log error
		go server.Serve(listener)
	}
	return nil
}

var errMissingTLS = errors.New("router: route not found or TLS not configured")

func (s *HTTPListener) listenAndServeTLS() error {
	for _, listener := range s.tlsListeners {
		listener.Close()
	}
	s.tlsListeners = nil
	for _, addr := range s.TLSAddrs {
		port, _ := strconv.Atoi(mustPortFromAddr(addr))
		certForHandshake := func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			r := s.findRoute(hello.ServerName, port, "/")
			if r == nil {
				return nil, errMissingTLS
			}
			if r.keypair != nil {
				return r.keypair, nil
			}
			// Included app routes often have no cert of their own. The
			// bootstrap cert is *.$CLUSTER_DOMAIN, so HTTPS still works.
			return &s.keypair, nil
		}
		tlsConfig := tlsconfig.SecureCiphers(&tls.Config{
			GetCertificate: certForHandshake,
			Certificates:   []tls.Certificate{s.keypair},
			NextProtos:     []string{http2.NextProtoTLS, "h2-14"},
		})
		if s.LegacyTLSVersions {
			tlsConfig.MinVersion = tls.VersionTLS10
		} else {
			tlsConfig.MinVersion = tls.VersionTLS12
		}

		l, err := listenFunc("tcp4", addr)
		if err != nil {
			return listenErr{addr, err}
		}
		if s.proxyProtocol {
			l = proxyproto.Listener{Listener: l}
		}
		listener := tls.NewListener(l, tlsConfig)
		s.tlsListeners = append(s.tlsListeners, listener)

		handler := fwdProtoHandler{
			Handler: s,
			Proto:   "https",
			Port:    mustPortFromAddr(listener.Addr().String()),
		}

		http2Server := &http2.Server{
			IdleTimeout: httpIdleTimeout,
		}
		http2Handler := func(hs *http.Server, c *tls.Conn, h http.Handler) {
			http2Server.ServeConn(c, &http2.ServeConnOpts{
				Handler:    handler,
				BaseConfig: hs,
			})
		}

		server := &http.Server{
			Addr:              listener.Addr().String(),
			Handler:           handler,
			IdleTimeout:       httpIdleTimeout,
			ReadHeaderTimeout: httpHeaderTimeout,
			TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){
				http2.NextProtoTLS: http2Handler,
				"h2-14":            http2Handler,
			},
		}

		// TODO: log error
		go server.Serve(listener)
	}

	return nil
}

func (s *HTTPListener) findRoute(host string, portInt int, path string) *httpRoute {
	host = strings.ToLower(host)
	if strings.Contains(host, ":") {
		host, _, _ = net.SplitHostPort(host)
	}
	port := strconv.Itoa(portInt)
	for _, defaultPort := range s.defaultPorts {
		if defaultPort == portInt {
			port = "0"
		}
	}
	domain := net.JoinHostPort(host, port)
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	if tree, ok := s.domains[domain]; ok {
		return tree.Lookup(path)
	}
	// handle wildcard domains up to 5 subdomains deep, from most-specific to
	// least-specific
	d := strings.SplitN(domain, ".", 5)
	for i := len(d); i > 0; i-- {
		if tree, ok := s.domains["*."+strings.Join(d[len(d)-i:], ".")]; ok {
			return tree.Lookup(path)
		}
	}
	// use catch-all if available
	if tree, ok := s.domains[net.JoinHostPort("*", port)]; ok {
		return tree.Lookup(path)
	}
	return nil
}

func fail(w http.ResponseWriter, code int) {
	msg := []byte(http.StatusText(code) + "\n")
	w.Header().Set("Content-Length", strconv.Itoa(len(msg)))
	w.WriteHeader(code)
	w.Write(msg)
}

const acmeChallengePath = "/.well-known/acme-challenge/"

func (s *HTTPListener) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	ctx = ctxhelper.NewContextStartTime(ctx, time.Now())

	host := req.Host
	// fwdProtoHandler pushes the "real" port onto the end of X-Forwarded-Port
	ports := strings.Split(req.Header["X-Forwarded-Port"][0], ", ")
	port, _ := strconv.Atoi(ports[len(ports)-1])
	r := s.findRoute(host, port, req.URL.Path)
	// The cluster's own ACME responder comes first, on every host
	if strings.HasPrefix(req.URL.Path, acmeChallengePath) && s.serveACMEChallenge(w, req, r != nil) {
		return
	}
	if r == nil {
		fail(w, 404)
		return
	}

	r.ServeHTTP(w, req.WithContext(ctx))
}

// A domain served by a listener, associated TLS certs,
// and link to backend service set.
type httpRoute struct {
	*router.HTTPRoute

	keypair *tls.Certificate
	service *service
	rp      *proxy.ReverseProxy
	caps    *httpConcurrency
}

// A service definition: name, and set of backends.
type service struct {
	name   string
	sc     *cache.ServiceCache
	refs   int
	wm     *WatchManager
	stream stream.Stream // set by follow, guarded by the owning listener's mtx
	cond   *sync.Cond    // its lock is for the next three
	reqs   map[string]int64
	up     map[string]*router.Backend // by job ID
	gone   bool                       // no route leads here any more
	// closed is set once the last route released the service. Guarded by
	// the owning listener's mtx.
	closed bool
}

// bindListenerService returns a discoverd-backed service, creating it if needed.
// cache.New blocks on EventKindCurrent and must not run while mtx is held.
func bindListenerService(mtx *sync.RWMutex, closed *bool, services map[string]*service, wm *WatchManager, d DiscoverdClient, name string, drain bool) (*service, error) {
	mtx.Lock()
	if *closed {
		mtx.Unlock()
		return nil, nil
	}
	if svc := services[name]; svc != nil {
		if drain {
			svc.follow()
		}
		mtx.Unlock()
		return svc, nil
	}
	mtx.Unlock()

	sc, err := cache.New(d.Service(name))
	if err != nil {
		return nil, err
	}

	mtx.Lock()
	defer mtx.Unlock()
	if *closed {
		sc.Close()
		return nil, nil
	}
	if svc := services[name]; svc != nil {
		sc.Close()
		if drain {
			svc.follow()
		}
		return svc, nil
	}
	svc := newService(name, sc, wm, drain)
	services[name] = svc
	return svc, nil
}

func newService(name string, sc *cache.ServiceCache, wm *WatchManager, trackBackends bool) *service {
	s := &service{
		name: name,
		sc:   sc,
		wm:   wm,
		cond: sync.NewCond(&sync.Mutex{}),
		reqs: make(map[string]int64),
		up:   make(map[string]*router.Backend),
	}
	if trackBackends {
		s.follow()
	}
	return s
}

// follow makes the service tell which backends are up, down and drained, if it does not
// yet: a route can get drain_backends later. The caller holds the owning listener's mtx,
// or is the only one who has the service.
func (s *service) follow() {
	if s.stream != nil || s.closed {
		return
	}
	events := make(chan *discoverd.Event)
	s.stream = s.sc.Watch(events, true)
	go s.watchBackends(events)
}

func (s *service) TrackRequestStart(backend string) {
	s.cond.L.Lock()
	s.reqs[backend]++
	s.cond.L.Unlock()
}

func (s *service) TrackRequestDone(backend string) {
	s.cond.L.Lock()
	if s.reqs[backend]--; s.reqs[backend] <= 0 {
		delete(s.reqs, backend)
		s.cond.Broadcast()
	}
	s.cond.L.Unlock()
}

func (s *service) Close() {
	if s.closed {
		return
	}
	s.closed = true
	if s.stream != nil {
		s.stream.Close()
		s.cond.L.Lock()
		s.gone = true
		for id := range s.up {
			s.down(id)
		}
		s.cond.L.Unlock()
	}
	s.sc.Close()
}

func (s *service) watchBackends(events chan *discoverd.Event) {
	for event := range events {
		s.handleBackendEvent(event)
	}
}

func (s *service) handleBackendEvent(event *discoverd.Event) {
	if event.Instance == nil {
		return
	}
	backend := &router.Backend{
		Service: s.name,
		Addr:    event.Instance.Addr,
		App:     event.Instance.Meta["FLYNN_APP_NAME"],
		JobID:   event.Instance.Meta["FLYNN_JOB_ID"],
	}
	s.cond.L.Lock()
	defer s.cond.L.Unlock()
	switch {
	case s.gone:
	case event.Kind == discoverd.EventKindUp:
		s.up[backend.JobID] = backend
		s.wm.Send(&router.Event{
			Event:   router.EventTypeBackendUp,
			Backend: backend,
		})
	case event.Kind == discoverd.EventKindDown:
		s.up[backend.JobID] = backend
		s.down(backend.JobID)
	}
}

// down ends a backend: its instance is gone, or the last route to the service. The caller
// holds the lock of cond.
func (s *service) down(jobID string) {
	backend := s.up[jobID]
	delete(s.up, jobID)
	s.wm.Send(&router.Event{
		Event:   router.EventTypeBackendDown,
		Backend: backend,
	})
	go s.waitForDrain(backend)
}

// waitForDrain sends the drained event when the requests in flight are done.
func (s *service) waitForDrain(backend *router.Backend) {
	s.cond.L.Lock()
	for s.reqs[backend.Addr] > 0 {
		s.cond.Wait()
	}
	s.cond.L.Unlock()
	s.wm.Send(&router.Event{
		Event:   router.EventTypeBackendDrained,
		Backend: backend,
	})
}

func (r *httpRoute) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	start, _ := ctxhelper.StartTimeFromContext(req.Context())
	req.Header.Set("X-Request-Start", strconv.FormatInt(start.UnixNano()/int64(time.Millisecond), 10))
	setRequestID(req)

	if r.caps != nil {
		limit, inflight, ok := r.caps.tryAcquire(r.ID, r.ParentRef)
		if !ok {
			logger.Error("http concurrency limit",
				"status", http.StatusServiceUnavailable,
				"parent_ref", r.ParentRef,
				"service", r.Service,
				"domain", r.Domain,
				"limit", limit,
				"in_flight", inflight,
				"request_id", req.Header.Get("X-Request-Id"),
			)
			writeHTTPConcurrencyLimited(w)
			return
		}
		defer r.caps.release(r.ID, r.ParentRef)
	}

	r.rp.ServeHTTP(w, req)
}

// enforcedHTTPLimit reports the cap currently applied to parent. Tests use it.
// The request path does not.
func (s *HTTPListener) enforcedHTTPLimit(parent string) int64 {
	if s.caps == nil {
		return 0
	}
	return s.caps.limitFor(parent)
}

func mustPortFromAddr(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		panic(err)
	}
	return port
}

var validRequestIDPattern = regexp.MustCompile("^[a-zA-Z0-9+/=-]+$")

func setRequestID(req *http.Request) {
	clientHeader := req.Header.Get("X-Request-Id")
	if clientHeader == "" || len(clientHeader) < 20 || len(clientHeader) > 200 || !validRequestIDPattern.MatchString(clientHeader) {
		req.Header.Set("X-Request-Id", random.UUID())
	}
}

func backendFunc(service string, f func() []*discoverd.Instance) proxy.BackendListFunc {
	return func() []*router.Backend {
		instances := f()
		backends := make([]*router.Backend, len(instances))
		for i, inst := range instances {
			backends[i] = &router.Backend{
				Service: service,
				Addr:    inst.Addr,
				App:     inst.Meta["FLYNN_APP_NAME"],
				JobID:   inst.Meta["FLYNN_JOB_ID"],
			}
		}
		return backends
	}
}
