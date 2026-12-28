package server

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	log "github.com/inconshreveable/log15"
	"github.com/julienschmidt/httprouter"
	"github.com/randy-girard/flynn/discoverd/client"
	dt "github.com/randy-girard/flynn/discoverd/types"
	hh "github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/sse"
	"github.com/randy-girard/flynn/pkg/status"
	"github.com/randy-girard/flynn/pkg/stream"
)

// StreamBufferSize is the size of the channel buffer used for event
// subscription, and the number of live events a subscriber may fall behind
// before the store drops it. The initial snapshot sent by Subscribe does not
// count against it (CORE-23).
const StreamBufferSize = 64

// LiveHeadroom is how many live events a subscriber can be behind before it is dropped.
// Raft commits writes in batches, so 600 jobs that start together are 600 events in half a
// second, and flynn-host runs a command for each. A dropped subscriber connects again and
// reads the whole service, on every host at the same time (CORE-23-F2). 16 KB each.
const LiveHeadroom = 2048

func loggerFn(handler http.Handler, logger log.Logger, clientIP string, rw *hh.ResponseWriter, req *http.Request) {
	start := time.Now()
	handler.ServeHTTP(rw, req)
	switch rw.Status() {
	case 200, 307, 0: // 0 == 200 OK
	default:
		logger.Info("request completed", "method", req.Method, "path", req.URL.Path, "client_ip", clientIP, "status", rw.Status(), "duration", time.Since(start))
	}
}

// NewHandler returns a new instance of Handler.
func NewHandler(proxy bool, peers []string) *Handler {
	r := httprouter.New()

	h := &Handler{Handler: r, Now: time.Now}
	h.Shutdown.Store(false)

	h.Peers = peers
	h.Proxy.Store(proxy)

	// SEC-009: read auth key from environment
	h.AuthKey = os.Getenv("DISCOVERD_AUTH_KEY")

	if os.Getenv("DEBUG") != "" {
		h.Handler = hh.ContextInjector("discoverd", hh.NewRequestLoggerCustom(h.Handler, loggerFn))
	}

	r.HandlerFunc("GET", status.Path, status.HealthyHandler.ServeHTTP)

	r.PUT("/services/:service", h.servePutService)
	r.DELETE("/services/:service", h.serveDeleteService)
	r.GET("/services/:service", h.serveGetService)

	r.PUT("/services/:service/meta", h.servePutServiceMeta)
	r.GET("/services/:service/meta", h.serveGetServiceMeta)

	r.PUT("/services/:service/instances/:instance_id", h.servePutInstance)
	r.DELETE("/services/:service/instances/:instance_id", h.serveDeleteInstance)
	r.GET("/services/:service/instances", h.serveGetInstances)
	r.POST("/heartbeats", h.servePostHeartbeats)

	r.PUT("/services/:service/leader", h.servePutLeader)
	r.GET("/services/:service/leader", h.serveGetLeader)

	r.GET("/raft/leader", h.serveGetRaftLeader)
	r.GET("/raft/peers", h.serveGetRaftPeers)
	r.PUT("/raft/peers/:peer", h.servePutRaftPeer)
	r.DELETE("/raft/peers/:peer", h.serveDeleteRaftPeer)
	r.POST("/raft/promote", h.servePromote)
	r.POST("/raft/demote", h.serveDemote)

	r.GET("/ping", h.servePing)

	r.POST("/shutdown", h.serveShutdown)
	return h
}

// Handler represents an HTTP handler for the Store.
type Handler struct {
	http.Handler
	AuthKey  string       // SEC-009: auth key for discoverd API
	Shutdown atomic.Value // bool
	Proxy    atomic.Value // bool
	Main     interface {
		Deregister() error
		Close() (dt.TargetLogIndex, error)
		Promote() error
		Demote() error
	}
	Store interface {
		Leader() string
		IsLeader() bool
		AddService(service string, config *discoverd.ServiceConfig) error
		RemoveService(service string) error
		SetServiceMeta(service string, meta *discoverd.ServiceMeta) error
		ServiceMeta(service string) *discoverd.ServiceMeta
		AddInstance(service string, inst *discoverd.Instance) error
		HeartbeatBatch(stamps []discoverd.HeartbeatStamp) (discoverd.HeartbeatBatchResult, error)
		RemoveInstance(service, id string) error
		Instances(service string) ([]*discoverd.Instance, error)
		Config(service string) *discoverd.ServiceConfig
		SetServiceLeader(service, id string) error
		ServiceLeader(service string) (*discoverd.Instance, error)
		Subscribe(service string, sendCurrent bool, kinds discoverd.EventKind, ch chan *discoverd.Event) stream.Stream

		AddPeer(peer string) error
		RemovePeer(peer string) error
		GetPeers() ([]string, error)
		LastIndex() uint64
	}
	Peers []string
	// Now is time.Now, except in a test.
	Now      func() time.Time
	raftAway raftAway
}

// Whitelisted endpoints won't be proxied.
func proxyWhitelisted(r *http.Request) bool {
	for _, url := range []string{"/raft/promote", "/raft/demote", "/shutdown"} {
		if strings.HasPrefix(r.URL.Path, url) {
			return true
		}
	}
	return false
}

// requestAuthenticated reports whether r presents the configured Auth-Key
// header or Basic password. An empty AuthKey is never authenticated.
func (h *Handler) requestAuthenticated(r *http.Request) bool {
	if h.AuthKey == "" {
		return false
	}
	var token string
	if v := r.Header.Get("Auth-Key"); v != "" {
		token = v
	} else if _, password, ok := r.BasicAuth(); ok {
		token = password
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(h.AuthKey)) == 1
}

// publishTopology reports whether this response may include the raft peer
// list. /ping and /.well-known/status stay reachable without a key, so they
// carry Discoverd-Peers only when the request authenticated.
func (h *Handler) publishTopology(r *http.Request) bool {
	if r.URL.Path != status.Path && r.URL.Path != "/ping" {
		return true
	}
	return h.requestAuthenticated(r)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// SEC-009: authenticate requests if an auth key is configured
	if h.AuthKey != "" && r.URL.Path != status.Path && r.URL.Path != "/ping" && !h.requestAuthenticated(r) {
		hh.Error(w, hh.JSONError{
			Code:    hh.UnauthorizedErrorCode,
			Message: "valid Auth-Key header or Basic auth password required",
		})
		return
	}

	if h.Shutdown.Load().(bool) {
		hh.ServiceUnavailableError(w, "discoverd: shutting down")
		return
	}
	// If running in proxy mode then redirect requests to a random peer
	if h.Proxy.Load().(bool) {
		if !proxyWhitelisted(r) {
			// TODO(jpg): Should configuring the peer in proxy mode with no peers be impossible?
			host := h.Peers[rand.Intn(len(h.Peers))]
			redirectToHost(w, r, host)
			return
		}
	} else if h.sendsAway(w, r) {
		return
	} else if h.publishTopology(r) {
		// Send current peer list and index to the client so it can keep the list of
		// peers in sync with the cluster. Unauthenticated /ping and
		// /.well-known/status stay 200 without this header. A server without a leader
		// may be out of raft, with only itself in its list: the client keeps its own.
		if h.Store.Leader() != "" {
			if peers, err := h.Store.GetPeers(); err == nil {
				w.Header().Set(dt.PeersHeader, strings.Join(peers, ","))
			}
		}
		w.Header().Set(dt.IndexHeader, strconv.FormatUint(h.Store.LastIndex(), 10))
	}
	h.Handler.ServeHTTP(w, r)
	return
}

// servePutService creates a service.
func (h *Handler) servePutService(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	// Retrieve the path parameter.
	service := params.ByName("service")
	if err := ValidServiceName(service); err != nil {
		hh.ValidationError(w, "", err.Error())
		return
	}

	// Read config from the request.
	config := &discoverd.ServiceConfig{}
	if err := hh.DecodeJSON(r, config); err != nil {
		hh.Error(w, err)
		return
	}

	// Add the service to the store.
	if err := h.Store.AddService(service, config); err == ErrNotLeader {
		h.redirectToLeader(w, r)
		return
	} else if IsServiceExists(err) {
		hh.ObjectExistsError(w, err.Error())
		return
	} else if err != nil {
		hh.Error(w, err)
		return
	}
}

// serveDeleteService removes a service from the store by name.
func (h *Handler) serveDeleteService(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	// Retrieve the path parameter.
	service := params.ByName("service")
	if err := ValidServiceName(service); err != nil {
		hh.ValidationError(w, "", err.Error())
		return
	}

	// Delete from the store.
	if err := h.Store.RemoveService(params.ByName("service")); err == ErrNotLeader {
		h.redirectToLeader(w, r)
		return
	} else if IsNotFound(err) {
		hh.ObjectNotFoundError(w, err.Error())
		return
	} else if err != nil {
		hh.Error(w, err)
		return
	}
}

// serveGetService streams service events to the client.
func (h *Handler) serveGetService(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	// This should only return a stream if the Accept header is
	// text/event-stream (and return a 406 otherwise), but we
	// always return a stream due to Go's http.Client not
	// maintaining headers through a redirect.
	//
	// See https://github.com/randy-girard/flynn/issues/1880
	h.serveStream(w, params, discoverd.EventKindAll)
}

// serveServiceMeta sets the metadata for a service.
func (h *Handler) servePutServiceMeta(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	// Read the metadata from the request.
	meta := &discoverd.ServiceMeta{}
	if err := hh.DecodeJSON(r, meta); err != nil {
		hh.Error(w, err)
		return
	}

	// Update the meta in the store.
	if err := h.Store.SetServiceMeta(params.ByName("service"), meta); err == ErrNotLeader {
		h.redirectToLeader(w, r)
		return
	} else if IsNotFound(err) {
		hh.ObjectNotFoundError(w, err.Error())
		return
	} else if hh.IsRetryableError(err) && meta.WriteID == "" {
		// This client does not name its writes. If it sent this one again, it
		// could take it for somebody else's.
		hh.Error(w, hh.JSONError{Code: hh.ServiceUnavailableErrorCode, Message: err.Error()})
		return
	} else if err != nil {
		hh.Error(w, err)
		return
	}

	// Write meta back to response.
	meta.WriteID = ""
	hh.JSON(w, 200, meta)
}

// serveGetServiceMeta returns the metadata for a service.
func (h *Handler) serveGetServiceMeta(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	// Read path parameter.
	service := params.ByName("service")

	// A store still re-applying its log may not have the meta yet. A 404
	// made a v20261114.0 sirenia primary republish at index 0 and stall
	// (EDGE-119); a 503 makes the client ask another peer.
	if h.storeCatchingUp(w) {
		return
	}

	// Read meta from the store.
	meta := h.Store.ServiceMeta(service)
	if meta == nil {
		hh.ObjectNotFoundError(w, "service meta not found")
		return
	}

	// Write meta to the response.
	hh.JSON(w, 200, meta)
}

// servePutInstance adds an instance to a service.
func (h *Handler) servePutInstance(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	// Read path parameter.
	service := params.ByName("service")

	// Read instance from request.
	inst := &discoverd.Instance{}
	if err := json.NewDecoder(r.Body).Decode(inst); err != nil {
		hh.Error(w, err)
		return
	}

	// Ensure instance is valid.
	if err := inst.Valid(); err != nil {
		hh.ValidationError(w, "", err.Error())
		return
	}

	// Add instance to service in the store.
	if err := h.Store.AddInstance(service, inst); err == ErrNotLeader {
		h.redirectToLeader(w, r)
		return
	} else if IsNotFound(err) {
		hh.ObjectNotFoundError(w, err.Error())
		return
	} else if err != nil {
		hh.Error(w, err)
		return
	}
}

// servePostHeartbeats stamps ids the leader already has. Missing ids are
// listed in the body. This route does not create instances or change
// Addr, Proto, or Meta. Proxies and non-leaders redirect before a 200.
func (h *Handler) servePostHeartbeats(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
	// A batch of 4096 ids is well under a megabyte. Larger bodies are rejected
	// before the stamp loop so one client cannot pin the leader.
	if r.ContentLength > 1<<20 {
		hh.ValidationError(w, "instances", "heartbeat batch is too large")
		return
	}
	var body discoverd.HeartbeatBatch
	if err := hh.DecodeJSON(r, &body); err != nil {
		hh.Error(w, err)
		return
	}
	if len(body.Instances) > discoverd.MaxHeartbeatBatch {
		hh.ValidationError(w, "instances", fmt.Sprintf("at most %d heartbeats per request", discoverd.MaxHeartbeatBatch))
		return
	}
	for _, st := range body.Instances {
		if err := ValidServiceName(st.Service); err != nil {
			hh.ValidationError(w, "service", err.Error())
			return
		}
		if st.ID == "" {
			hh.ValidationError(w, "id", "instance id must be set")
			return
		}
	}
	res, err := h.Store.HeartbeatBatch(body.Instances)
	if err == ErrNotLeader {
		h.redirectToLeader(w, r)
		return
	} else if err != nil {
		hh.Error(w, err)
		return
	}
	hh.JSON(w, 200, res)
}

// serveDeleteInstance removes an instance from the store by name.
func (h *Handler) serveDeleteInstance(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	// Retrieve path parameters.
	service := params.ByName("service")
	instanceID := params.ByName("instance_id")

	// Remove instance from the store.
	if err := h.Store.RemoveInstance(service, instanceID); err == ErrNotLeader {
		h.redirectToLeader(w, r)
		return
	} else if IsNotFound(err) {
		hh.ObjectNotFoundError(w, err.Error())
		return
	} else if err != nil {
		hh.Error(w, err)
		return
	}
}

// storeCatchingUp answers a retryable 503 while a restarted store is still
// re-applying its log, as streams already do. Its instance list is the last
// snapshot until then (EDGE-69); the discoverd client fails over to another
// peer on a retryable error but keeps its pin on a 404 or a stale 200.
func (h *Handler) storeCatchingUp(w http.ResponseWriter) bool {
	c, ok := h.Store.(interface{ CatchingUp() bool })
	if !ok || !c.CatchingUp() {
		return false
	}
	hh.ServiceUnavailableError(w, ErrCatchingUp.Error())
	return true
}

// serveGetInstances returns a list of all instances for a service.
func (h *Handler) serveGetInstances(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	// If the client is requesting a stream, then handle as a stream.
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		h.serveStream(w, params, discoverd.EventKindUp|discoverd.EventKindUpdate|discoverd.EventKindDown)
		return
	}

	// Otherwise read instances from the store.
	if h.storeCatchingUp(w) {
		return
	}
	instances, err := h.Store.Instances(params.ByName("service"))
	if err != nil {
		hh.Error(w, err)
		return
	} else if instances == nil {
		hh.ObjectNotFoundError(w, fmt.Sprintf("service not found: %q", params.ByName("service")))
		return
	}

	// Write instances to the response. AUTH_KEY is never returned (SEC-028).
	hh.JSON(w, 200, redactInstances(instances))
}

// servePutLeader sets the leader for a service.
func (h *Handler) servePutLeader(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	// Retrieve path parameters.
	service := params.ByName("service")

	// Only the raft leader has every applied AddService. A follower peer can
	// lag behind the AddService the caller just made and would answer "not
	// manual" from its stale config (NEW-19), so it forwards the claim.
	if !h.Store.IsLeader() {
		h.redirectToLeader(w, r)
		return
	}

	// Check if the service allows manual leader election.
	config := h.Store.Config(service)
	if config == nil || config.LeaderType != discoverd.LeaderTypeManual {
		hh.ValidationError(w, "", "service leader election type is not manual")
		return
	}

	// Read instance from the request.
	inst := &discoverd.Instance{}
	if err := hh.DecodeJSON(r, inst); err != nil {
		hh.Error(w, err)
		return
	}

	// Manually set the leader on the service.
	if err := h.Store.SetServiceLeader(service, inst.ID); err == ErrNotLeader {
		h.redirectToLeader(w, r)
		return
	} else if err != nil {
		hh.Error(w, err)
		return
	}
}

// serveGetLeader returns the current leader for a service.
func (h *Handler) serveGetLeader(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	// Process as a stream if that's what the client wants.
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		h.serveStream(w, params, discoverd.EventKindLeader)
		return
	}

	// Otherwise retrieve the current leader.
	if h.storeCatchingUp(w) {
		return
	}
	service := params.ByName("service")
	leader, err := h.Store.ServiceLeader(service)
	if err != nil {
		hh.Error(w, err)
		return
	} else if leader == nil {
		hh.ObjectNotFoundError(w, "no leader found")
		return
	}

	// Write leader to the response. AUTH_KEY is never returned (SEC-028).
	hh.JSON(w, 200, redactInstance(leader))
}

// servePing returns a 200 OK.
func (h *Handler) servePing(w http.ResponseWriter, r *http.Request, params httprouter.Params) {}

func (h *Handler) serveShutdown(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	// deregister the server before marking as shutdown as deregistration
	// is performed using the HTTP server
	if err := h.Main.Deregister(); err != nil {
		hh.Error(w, err)
		return
	}
	h.Shutdown.Store(true)
	targetLogIndex, err := h.Main.Close()
	if err != nil {
		hh.Error(w, err)
		return
	}
	hh.JSON(w, 200, targetLogIndex)
}

// servePromote attempts to promote this discoverd peer to a raft peer
func (h *Handler) servePromote(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	if err := h.Main.Promote(); err != nil {
		hh.Error(w, err)
		return
	}
}

// serveDemote attempts to demote this peer from a raft peer to a proxy
func (h *Handler) serveDemote(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	if err := h.Main.Demote(); err != nil {
		hh.Error(w, err)
		return
	}
}

// serveStream creates a subscription and streams out events in SSE format.
func (h *Handler) serveStream(w http.ResponseWriter, params httprouter.Params, kind discoverd.EventKind) {
	// Create a buffered channel to receive events.
	ch := make(chan *discoverd.Event, StreamBufferSize)

	// Subscribe to events on the store.
	service := params.ByName("service")
	stream := h.Store.Subscribe(service, true, kind, ch)
	if err := stream.Err(); err == ErrCatchingUp {
		hh.ServiceUnavailableError(w, err.Error())
		return
	}

	redacted := make(chan *discoverd.Event, StreamBufferSize)
	done := make(chan struct{})
	go func() {
		defer close(redacted)
		for {
			select {
			case ev, ok := <-ch:
				if !ok {
					return
				}
				select {
				case redacted <- redactEvent(ev):
				case <-done:
					return
				}
			case <-done:
				return
			}
		}
	}()

	// Create and serve an SSE stream.
	s := sse.NewStream(w, redacted, nil)
	s.Serve()
	s.Wait()
	close(done)
	stream.Close()

	// Check if there was an error while closing.
	if err := stream.Err(); err != nil {
		s.CloseWithError(err)
	}
}

// serveGetRaftLeader returns the current raft leader.
func (h *Handler) serveGetRaftLeader(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	leader := h.Store.Leader()
	if leader == "" {
		hh.ServiceUnavailableError(w, ErrNoKnownLeader.Error())
		return
	}

	hh.JSON(w, 200, dt.RaftLeader{Host: h.Store.Leader()})
}

// serveGetRaftPeers returns the current raft peers.
func (h *Handler) serveGetRaftPeers(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	peers, err := h.Store.GetPeers()
	if err != nil {
		hh.Error(w, err)
	}

	hh.JSON(w, 200, peers)
}

// servePutRaftNodes joins a peer to the store cluster.
func (h *Handler) servePutRaftPeer(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	peer := params.ByName("peer")
	if err := h.Store.AddPeer(peer); err == ErrNotLeader {
		h.redirectToLeader(w, r)
		return
	} else if err != nil {
		hh.Error(w, err)
		return
	}
	var targetLogIndex dt.TargetLogIndex
	targetLogIndex.LastIndex = h.Store.LastIndex()
	hh.JSON(w, 200, targetLogIndex)
}

// serveDeleteRaftNodes removes a peer to the store cluster.
func (h *Handler) serveDeleteRaftPeer(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	peer := params.ByName("peer")
	if err := h.Store.RemovePeer(peer); err == ErrNotLeader {
		h.redirectToLeader(w, r)
		return
	} else if err != nil {
		hh.Error(w, err)
		return
	}
}

// redirectToLeader redirects the request to the current known leader.
func (h *Handler) redirectToLeader(w http.ResponseWriter, r *http.Request) {
	// Find the current leader.
	leader := h.Store.Leader()
	if leader == "" {
		hh.ServiceUnavailableError(w, ErrNoKnownLeader.Error())
		return
	}

	redirectToHost(w, r, leader)
}

func redirectToHost(w http.ResponseWriter, r *http.Request, hostport string) {
	// Create the redirection URL.
	u := *r.URL
	if r.TLS == nil {
		u.Scheme = "http"
	} else {
		u.Scheme = "https"
	}

	// Assume the host port is the same as this handler.
	host, _, _ := net.SplitHostPort(hostport)
	_, port, _ := net.SplitHostPort(r.Host)
	u.Host = net.JoinHostPort(host, port)

	// Redirect request to new host.
	http.Redirect(w, r, u.String(), http.StatusTemporaryRedirect)
}

// instanceAuthKeyMeta is the controller cluster-admin key previously published
// on discoverd instances (SEC-028). It is stored for mixed-version fallback
// but never returned over the HTTP API.
const instanceAuthKeyMeta = "AUTH_KEY"

func redactInstance(inst *discoverd.Instance) *discoverd.Instance {
	if inst == nil || inst.Meta == nil {
		return inst
	}
	if _, ok := inst.Meta[instanceAuthKeyMeta]; !ok {
		return inst
	}
	cp := inst.Copy()
	meta := make(map[string]string, len(inst.Meta)-1)
	for k, v := range inst.Meta {
		if k == instanceAuthKeyMeta {
			continue
		}
		meta[k] = v
	}
	cp.Meta = meta
	return cp
}

func redactInstances(instances []*discoverd.Instance) []*discoverd.Instance {
	if len(instances) == 0 {
		return instances
	}
	out := make([]*discoverd.Instance, len(instances))
	for i, inst := range instances {
		out[i] = redactInstance(inst)
	}
	return out
}

func redactEvent(ev *discoverd.Event) *discoverd.Event {
	if ev == nil || ev.Instance == nil {
		return ev
	}
	redacted := redactInstance(ev.Instance)
	if redacted == ev.Instance {
		return ev
	}
	cp := *ev
	cp.Instance = redacted
	return &cp
}
