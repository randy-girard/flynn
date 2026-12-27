package dialer

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A database server whose host loses power sends no reset. A query on a connection to it
// has to fail within DeadPeerTimeout, or the process hangs for a quarter of an hour.
func TestDatabaseDialerNoticesADeadPeer(t *testing.T) {
	ka := Database().KeepAliveConfig
	if !ka.Enable {
		t.Fatal("no keepalive")
	}
	if after := ka.Idle + ka.Interval*time.Duration(ka.Count); after > DeadPeerTimeout {
		t.Errorf("keepalive notices it after %s", after)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	conn, err := DialDatabase(context.Background(), "tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if runtime.GOOS != "linux" {
		t.Skip("TCP_USER_TIMEOUT is set on Linux only")
	}
	if got := userTimeout(t, conn.(*net.TCPConn)); got != DeadPeerTimeout {
		t.Errorf("TCP_USER_TIMEOUT %s, want %s", got, DeadPeerTimeout)
	}
}

func TestDialDatabaseGivesUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if conn, err := DialDatabase(ctx, "tcp", "127.0.0.1:1"); err == nil {
		conn.Close()
		t.Fatal("connected with a canceled context")
	}
	if Database().Timeout <= 0 || Database().Timeout > DeadPeerTimeout {
		t.Errorf("a connect to a host that is gone waits %s", Database().Timeout)
	}
}

// DATABASE_URL can name the directory of a socket. TCP_USER_TIMEOUT does not exist there.
func TestDialDatabaseOpensAUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "sock") // the path has to be short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	conn, err := DialDatabase(context.Background(), "unix", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}
