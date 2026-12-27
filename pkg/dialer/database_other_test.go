//go:build !linux

package dialer

import (
	"net"
	"testing"
	"time"
)

func userTimeout(*testing.T, *net.TCPConn) time.Duration { return 0 }
