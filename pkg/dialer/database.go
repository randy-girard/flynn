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

// DropLostClient sets the parameters of a connection to Postgres so that the server ends it
// about 25 seconds after the host of the client was lost. Its locks go then. Without this
// they stay for two hours, or for 15 minutes when the server was sending an answer. The server
// also ends a client that is alive and reads nothing of an answer for 25 seconds:
//
//	dialer.DropLostClient(cfg.ConnConfig.RuntimeParams)
func DropLostClient(params map[string]string) {
	params["tcp_keepalives_idle"] = "10"
	params["tcp_keepalives_interval"] = "5"
	params["tcp_keepalives_count"] = "3"
	params["tcp_user_timeout"] = "25000" // keepalives do not count while data is on its way
}

// DialDatabase is the DialFunc for a pool of pgx v5, which the plugins use:
//
//	cfg.ConnConfig.DialFunc = dialer.DialDatabase
func DialDatabase(ctx context.Context, network, addr string) (net.Conn, error) {
	return Database().DialContext(ctx, network, addr)
}
