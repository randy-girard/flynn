package proxy

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/pkg/connutil"
	router "github.com/randy-girard/flynn/router/types"
)

// send is a client of a TCP route to backends.
func send(t *testing.T, backends []*router.Backend, msg string) string {
	t.Helper()
	log := log15.New()
	log.SetHandler(log15.DiscardHandler())
	p := NewReverseProxy(ReverseProxyConfig{
		BackendListFunc: func() []*router.Backend { return backends },
		RequestTracker:  nopTracker{},
		Logger:          log,
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if conn, err := ln.Accept(); err == nil {
			p.ServeConn(context.Background(), connutil.CloseNotifyConn(conn))
		}
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	conn.Write([]byte(msg))
	conn.(*net.TCPConn).CloseWrite()
	b, _ := io.ReadAll(conn)
	return string(b)
}

// A TCP route whose backends are all down closes the connection of the client.
func TestNoBackendAnswers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	for name, backends := range map[string][]*router.Backend{"none": nil, "one that is down": {{Addr: addr}}} {
		if got := send(t, backends, "ping"); got != "" {
			t.Errorf("%s: %q", name, got)
		}
	}
}
