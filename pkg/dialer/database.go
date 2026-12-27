package dialer

import (
	"context"
	"net"
	"time"
)

// DeadPeerTimeout is how long a connection to a database lives on after the host of the
// server disappeared without a reset (power loss, network loss). The kernel would keep it
// for 15 minutes and more: a query hangs for that long, and a few of them use up a pool.
const DeadPeerTimeout = 30 * time.Second

// Database returns a dialer for connections to a database.
func Database() *net.Dialer {
	return &net.Dialer{
		Timeout: 10 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     15 * time.Second,
			Interval: 5 * time.Second,
			Count:    3,
		},
		Control: setTCPUserTimeout(DeadPeerTimeout),
	}
}

// DialDatabase is the DialFunc for a pool of pgx v5, which the plugins use:
//
//	cfg.ConnConfig.DialFunc = dialer.DialDatabase
func DialDatabase(ctx context.Context, network, addr string) (net.Conn, error) {
	return Database().DialContext(ctx, network, addr)
}
