package router

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// DefaultMaxConcurrentRequests is the in-flight HTTP request cap for one app
// on one router process when a route omits max_concurrent_requests. Routers
// do not multiply it by host count.
const DefaultMaxConcurrentRequests = 512

// MaxMaxConcurrentRequests is the largest cap stored on an HTTP route.
const MaxMaxConcurrentRequests = 1000000

// Certificate describes a TLS certificate for one or more routes
type Certificate struct {
	// ID is the unique ID of this Certificate
	ID string `json:"id,omitempty"`
	// Routes contains the IDs of routes assigned to this cert
	Routes []string `json:"routes,omitempty"`
	// Cert is the optional TLS public certificate (HTTP routes, and TCP
	// routes with tls_mode=terminate).
	Cert string `json:"cert,omitempty"`
	// Key is the optional TLS private key (HTTP routes, and TCP routes
	// with tls_mode=terminate).
	Key string `json:"key,omitempty"`
	// Chain is a list of DER-encoded X.509 certificates (for managed certs).
	Chain [][]byte `json:"chain,omitempty"`
	// NoStrict disables strict certificate validation
	NoStrict bool `json:"no_strict,omitempty"`
	// CreatedAt is the time this cert was created.
	CreatedAt time.Time `json:"created_at,omitempty"`
	// UpdatedAt is the time this cert was last updated.
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// CertificateID is a typed certificate identifier
type CertificateID struct {
	Hash string
}

// String returns the string representation of the certificate ID
func (id CertificateID) String() string {
	return id.Hash
}

// KeyID is a typed key identifier
type KeyID struct {
	Hash string
}

// String returns the string representation of the key ID
func (id KeyID) String() string {
	return id.Hash
}

// ID returns a CertificateID based on the chain hash
func (c *Certificate) ID_() CertificateID {
	if len(c.Chain) == 0 {
		return CertificateID{}
	}
	h := sha256.New()
	for _, cert := range c.Chain {
		h.Write(cert)
	}
	return CertificateID{Hash: hex.EncodeToString(h.Sum(nil))}
}

// KeyID returns a KeyID based on the key hash
func (c *Certificate) KeyID() KeyID {
	if c.Key == "" {
		return KeyID{}
	}
	h := sha256.Sum256([]byte(c.Key))
	return KeyID{Hash: hex.EncodeToString(h[:])}
}

// Route is a struct that combines the fields of HTTPRoute and TCPRoute
// for easy JSON marshaling.
type Route struct {
	// Type is the type of Route, either "http" or "tcp".
	Type string `json:"type"`
	// ID is the unique ID of this route.
	ID string `json:"id,omitempty"`
	// ParentRef is an external opaque identifier used by the route creator for
	// filtering and correlation. It typically contains the app ID.
	ParentRef string `json:"parent_ref,omitempty"`
	// Service is the ID of the service.
	Service string `json:"service"`
	// Port is the TCP port to listen on.
	Port int32 `json:"port,omitempty"`
	// Leader is whether or not traffic should only be routed to the leader or
	// all instances
	Leader bool `json:"leader"`
	// CreatedAt is the time this Route was created.
	CreatedAt time.Time `json:"created_at,omitempty"`
	// UpdatedAt is the time this Route was last updated.
	UpdatedAt time.Time `json:"updated_at,omitempty"`

	// Domain is the hostname of this Route. HTTP routes multiplex on it
	// (SNI / Host). TCP routes store it for TLS identity and operator DNS
	// (for example postgres.clusterdomain).
	Domain string `json:"domain,omitempty"`

	// TLSMode is the TCP TLS handling: "" (plaintext), "passthrough"
	// (backend speaks TLS), or "terminate" (router wraps the listener).
	// HTTP routes ignore this field.
	TLSMode string `json:"tls_mode,omitempty"`

	// Certificate contains TLSCert and TLSKey
	Certificate *Certificate `json:"certificate,omitempty"`

	// ManagedCertificateDomain is the domain of the route's associated
	// managed certificate (Let's Encrypt). Used by HTTP routes and by TCP
	// routes with tls_mode=terminate.
	ManagedCertificateDomain *string `json:"managed_certificate_domain,omitempty"`

	// Deprecated in favor of Certificate
	LegacyTLSCert string `json:"tls_cert,omitempty"`
	LegacyTLSKey  string `json:"tls_key,omitempty"`

	// Sticky is whether or not to use sticky sessions for this route. It is only
	// used for HTTP routes.
	Sticky bool `json:"sticky,omitempty"`
	// Path is the optional prefix to route to this service. It's exclusive with
	// the TLS options and can only be set if a "default" route with the same domain
	// and no Path already exists in the route table.
	Path string `json:"path,omitempty"`

	// DrainBackends is whether or not to track requests and trigger
	// drain events on backend shutdown when all requests have completed
	// (used by the scheduler to only stop jobs once all requests have
	// completed).
	DrainBackends bool `json:"drain_backends,omitempty"`

	// DisableKeepAlives when set will disable keep-alives between the
	// router and backends for this route
	DisableKeepAlives bool `json:"disable_keep_alives,omitempty"`

	// MaxConcurrentRequests is the per-app limit of in-flight HTTP requests
	// on each router process. Same-app HTTP routes share one value. Zero
	// means the router default (DefaultMaxConcurrentRequests). TCP routes
	// leave it unset. This is not a connection or file-descriptor cap.
	MaxConcurrentRequests int `json:"max_concurrent_requests,omitempty"`

	// Included is set on read for the HTTP route Flynn creates with the app
	// ({app}.{DEFAULT_ROUTE_DOMAIN}). It is not stored.
	Included bool `json:"included,omitempty"`

	// Unreadable is why the key of the certificate cannot be decrypted. Only a client that asks
	// for such a route gets it (UnreadableHeader of the controller), without the Certificate.
	Unreadable string `json:"unreadable,omitempty"`
}

func (r Route) FormattedID() string {
	return r.Type + "/" + r.ID
}

func (r Route) HTTPRoute() *HTTPRoute {
	return &HTTPRoute{
		ID:            r.ID,
		ParentRef:     r.ParentRef,
		Service:       r.Service,
		Port:          int(r.Port),
		Leader:        r.Leader,
		DrainBackends: r.DrainBackends,
		CreatedAt:     r.CreatedAt,
		UpdatedAt:     r.UpdatedAt,

		Domain:                   r.Domain,
		Certificate:              r.Certificate,
		ManagedCertificateDomain: r.ManagedCertificateDomain,
		LegacyTLSCert:            r.LegacyTLSCert,
		LegacyTLSKey:             r.LegacyTLSKey,
		Sticky:                   r.Sticky,
		Path:                     r.Path,
		DisableKeepAlives:        r.DisableKeepAlives,
		MaxConcurrentRequests:    r.MaxConcurrentRequests,
	}
}

func (r Route) TCPRoute() *TCPRoute {
	return &TCPRoute{
		ID:            r.ID,
		ParentRef:     r.ParentRef,
		Service:       r.Service,
		Port:          int(r.Port),
		Leader:        r.Leader,
		DrainBackends: r.DrainBackends,
		CreatedAt:     r.CreatedAt,
		UpdatedAt:     r.UpdatedAt,

		Domain:                   r.Domain,
		TLSMode:                  r.TLSMode,
		Certificate:              r.Certificate,
		ManagedCertificateDomain: r.ManagedCertificateDomain,
		LegacyTLSCert:            r.LegacyTLSCert,
		LegacyTLSKey:             r.LegacyTLSKey,
	}
}

// HTTPRoute is an HTTP Route.
type HTTPRoute struct {
	ID            string
	ParentRef     string
	Service       string
	Port          int
	Leader        bool
	DrainBackends bool
	CreatedAt     time.Time
	UpdatedAt     time.Time

	Domain                   string
	Certificate              *Certificate `json:"certificate,omitempty"`
	ManagedCertificateDomain *string      `json:"managed_certificate_domain,omitempty"`
	LegacyTLSCert            string       `json:"tls_cert,omitempty"`
	LegacyTLSKey             string       `json:"tls_key,omitempty"`
	Sticky                   bool
	Path                     string
	DisableKeepAlives        bool
	MaxConcurrentRequests    int
}

func (r HTTPRoute) FormattedID() string {
	return "http/" + r.ID
}

func (r HTTPRoute) MarshalJSON() ([]byte, error) {
	return json.Marshal(r.ToRoute())
}

func (r HTTPRoute) ToRoute() *Route {
	return &Route{
		// common fields
		Type:          "http",
		ID:            r.ID,
		ParentRef:     r.ParentRef,
		Service:       r.Service,
		Port:          int32(r.Port),
		Leader:        r.Leader,
		DrainBackends: r.DrainBackends,
		CreatedAt:     r.CreatedAt,
		UpdatedAt:     r.UpdatedAt,

		// http-specific fields
		Domain:                   r.Domain,
		Certificate:              r.Certificate,
		ManagedCertificateDomain: r.ManagedCertificateDomain,
		LegacyTLSCert:            r.LegacyTLSCert,
		LegacyTLSKey:             r.LegacyTLSKey,
		Sticky:                   r.Sticky,
		Path:                     r.Path,
		DisableKeepAlives:        r.DisableKeepAlives,
		MaxConcurrentRequests:    r.MaxConcurrentRequests,
	}
}

// TCPRoute is a TCP Route.
type TCPRoute struct {
	ID            string
	ParentRef     string
	Service       string
	Port          int
	Leader        bool
	DrainBackends bool
	CreatedAt     time.Time
	UpdatedAt     time.Time

	Domain                   string
	TLSMode                  string
	Certificate              *Certificate `json:"certificate,omitempty"`
	ManagedCertificateDomain *string      `json:"managed_certificate_domain,omitempty"`
	LegacyTLSCert            string       `json:"tls_cert,omitempty"`
	LegacyTLSKey             string       `json:"tls_key,omitempty"`
}

func (r TCPRoute) FormattedID() string {
	return "tcp/" + r.ID
}

func (r TCPRoute) MarshalJSON() ([]byte, error) {
	return json.Marshal(r.ToRoute())
}

func (r TCPRoute) ToRoute() *Route {
	return &Route{
		Type:          "tcp",
		ID:            r.ID,
		ParentRef:     r.ParentRef,
		Service:       r.Service,
		Port:          int32(r.Port),
		Leader:        r.Leader,
		DrainBackends: r.DrainBackends,
		CreatedAt:     r.CreatedAt,
		UpdatedAt:     r.UpdatedAt,

		Domain:                   r.Domain,
		TLSMode:                  r.TLSMode,
		Certificate:              r.Certificate,
		ManagedCertificateDomain: r.ManagedCertificateDomain,
		LegacyTLSCert:            r.LegacyTLSCert,
		LegacyTLSKey:             r.LegacyTLSKey,
	}
}

type EventType string

const (
	EventTypeRouteSet       EventType = "set"
	EventTypeRouteRemove    EventType = "remove"
	EventTypeBackendUp      EventType = "backend-up"
	EventTypeBackendDown    EventType = "backend-down"
	EventTypeBackendDrained EventType = "backend-drained"
	// EventTypeCurrent comes after the routes and backends that there were at the start of a
	// stream. A router from before 2027 does not send it.
	EventTypeCurrent EventType = "current"
)

type Event struct {
	Event   EventType
	ID      string
	Route   *Route
	Backend *Backend
	Error   error
}

type Backend struct {
	Service string `json:"service"`
	Addr    string `json:"addr"`
	App     string `json:"app"`
	JobID   string `json:"job_id"`
	// TLSCA is the CA of a backend that takes only TLS. It is set for a route that
	// ends the TLS of the client; the router then connects with TLS.
	TLSCA string `json:"-"`
}

type StreamEvent struct {
	Event   EventType `json:"event"`
	Route   *Route    `json:"route,omitempty"`
	Backend *Backend  `json:"backend,omitempty"`
	Error   error     `json:"error,omitempty"`
}

type StreamEventsOptions struct {
	EventTypes []EventType
	// Once ends the stream when its connection drops, and tries to connect once.
	Once bool
}

// State counts what one router process holds. A number that grows while the cluster's
// routes do not is a leak.
type State struct {
	HTTP       ListenerState `json:"http"`
	TCP        ListenerState `json:"tcp"`
	Goroutines int           `json:"goroutines"`
}

type ListenerState struct {
	Services int `json:"services"` // each one is a watch on discoverd
	Routes   int `json:"routes"`
	Watchers int `json:"watchers"` // event streams, one for each scheduler
	// The rest is for HTTP. Domains have a tree of paths each, AppCounters are for the limit
	// of requests in flight, and BackendConnections are in use or idle.
	Domains            int   `json:"domains,omitempty"`
	AppCounters        int   `json:"app_counters,omitempty"`
	BackendConnections int64 `json:"backend_connections,omitempty"`
}

// ServiceMetrics is a snapshot of recent HTTP request latency for one
// discoverd service the router is proxying. Percentiles are milliseconds
// until the backend responded (TTFB), from requests in the recent window.
type ServiceMetrics struct {
	Service   string  `json:"service"`
	Requests  uint64  `json:"requests"`
	Errors    uint64  `json:"errors"`
	P50Millis float64 `json:"p50_ms"`
	P95Millis float64 `json:"p95_ms"`
	P99Millis float64 `json:"p99_ms"`
	// Samples is the in-window latency population used to compute the
	// percentiles. Omitted from public JSON unless the caller asked for it
	// (controller merge across router instances).
	Samples []float64 `json:"samples,omitempty"`
}
