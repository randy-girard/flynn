// Package client provides a client for the router API.
package client

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/randy-girard/flynn/pkg/appliancehttp"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/stream"
	router "github.com/randy-girard/flynn/router/types"
)

// ErrNotFound is returned when no route was found.
var ErrNotFound = errors.New("router: route not found")

type client struct {
	*httpclient.Client
}

// New uses the default discoverd client and returns a client.
func New() Client {
	return newRouterClient()
}

// NewWithHTTP does the same thing as New but uses the given *http.Client
func NewWithHTTP(http *http.Client) Client {
	c := newRouterClient()
	http.Transport = c.HTTP.Transport
	c.HTTP = http
	return c
}

// newRouterClient sends the cluster key from the environment
// (CONTROLLER_KEY, or the first AUTH_KEY entry): the router API refuses
// requests without it.
func newRouterClient() *client {
	return &client{Client: &httpclient.Client{
		ErrNotFound: ErrNotFound,
		URL:         "http://router-api.discoverd:5000",
		HTTP:        httphelper.RetryClient,
		Key:         appliancehttp.ClientKey(),
	}}
}

// NewWithAddr uses addr as the specified API url and returns a client.
func NewWithAddr(addr string) Client {
	c := newRouterClient()
	c.URL = fmt.Sprintf("http://%s", addr)
	return c
}

// NewWithAddrKey is NewWithAddr with an explicit cluster key.
func NewWithAddrKey(addr, key string) Client {
	c := newRouterClient()
	c.URL = fmt.Sprintf("http://%s", addr)
	c.Key = key
	return c
}

// Client is a client for the router API.
type Client interface {
	// StreamEvents streams router events with the given options
	StreamEvents(opts *router.StreamEventsOptions, output chan *router.StreamEvent) (stream.Stream, error)
	// GetMetrics returns recent HTTP request latency percentiles per backend service.
	GetMetrics() ([]router.ServiceMetrics, error)
	// GetMetricsWithSamples includes the in-window sample list for merging across routers.
	GetMetricsWithSamples() ([]router.ServiceMetrics, error)
}

func (c *client) StreamEvents(opts *router.StreamEventsOptions, output chan *router.StreamEvent) (stream.Stream, error) {
	if opts == nil {
		opts = &router.StreamEventsOptions{
			EventTypes: []router.EventType{router.EventTypeRouteSet, router.EventTypeRouteRemove},
		}
	}
	types := make([]string, len(opts.EventTypes))
	for i, t := range opts.EventTypes {
		types[i] = string(t)
	}
	return c.ResumingStreamWithOptions("GET", "/events?types="+strings.Join(types, ","), output,
		httpclient.StreamOptions{EndOnDisconnect: opts.Once, ConnectOnce: opts.Once})
}

func (c *client) GetMetrics() ([]router.ServiceMetrics, error) {
	return c.getMetrics("/metrics")
}

func (c *client) GetMetricsWithSamples() ([]router.ServiceMetrics, error) {
	return c.getMetrics("/metrics?samples=1")
}

func (c *client) getMetrics(path string) ([]router.ServiceMetrics, error) {
	var out []router.ServiceMetrics
	err := c.Get(path, &out)
	if out == nil {
		out = []router.ServiceMetrics{}
	}
	return out, err
}
