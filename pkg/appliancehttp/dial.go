package appliancehttp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"time"
)

// handshakeTimeout is how long an admin port can take for its TLS handshake.
var handshakeTimeout = 10 * time.Second

// DialAdmin is the DialTLSContext of an http.Transport for requests to the admin port of an
// engine (https URLs). tlsFor gives the TLS settings for a host, and whether that instance
// can still have an image from before this port had TLS. Such an image answers in plain
// HTTP. Then, and only for such an instance, the connection has no TLS. The request, with
// the key, is sent after that.
func DialAdmin(tlsFor func(host string) (cfg *tls.Config, old bool, err error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		cfg, old, err := tlsFor(host)
		if err != nil {
			return nil, err
		}
		d := &net.Dialer{Timeout: handshakeTimeout, KeepAlive: 30 * time.Second}
		conn, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		c := tls.Client(conn, cfg)
		hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
		defer cancel()
		if err = c.HandshakeContext(hctx); err == nil {
			return c, nil
		}
		conn.Close()
		var plain tls.RecordHeaderError
		if !errors.As(err, &plain) {
			return nil, err
		}
		if !old {
			return nil, fmt.Errorf("%s takes no TLS, and it must: %w", addr, err)
		}
		return d.DialContext(ctx, network, addr)
	}
}
