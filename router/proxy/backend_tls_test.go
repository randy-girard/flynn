package proxy

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/pkg/certgen"
	router "github.com/randy-girard/flynn/router/types"
)

// datastore answers with TLS only, like an instance of an engine. got has what came
// in, or "without TLS" and the bytes.
type datastore struct {
	ca, addr string
	got      chan string
}

// rawConn keeps the bytes that came over the wire.
type rawConn struct {
	net.Conn
	in []byte
}

func (c *rawConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.in = append(c.in, b[:n]...)
	return n, err
}

func startDatastore(t *testing.T) *datastore {
	t.Helper()
	ca, err := certgen.Generate(certgen.Params{IsCA: true})
	if err != nil {
		t.Fatal(err)
	}
	server, err := certgen.Generate(certgen.Params{Hosts: []string{"leader.clickhouse-river-kxmnpq.discoverd"}, CA: ca})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(server.PEM), []byte(server.KeyPEM))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	d := &datastore{ca: ca.PEM, addr: ln.Addr().String(), got: make(chan string, 8)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			raw := &rawConn{Conn: c}
			go func() {
				defer raw.Close()
				raw.SetDeadline(time.Now().Add(10 * time.Second))
				conn := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{pair}})
				b, _ := io.ReadAll(conn)
				if len(raw.in) > 0 && raw.in[0] != 22 { // no TLS handshake
					d.got <- "without TLS: " + string(raw.in)
					return
				}
				d.got <- string(b)
				if len(b) > 0 {
					conn.Write([]byte("answer to " + string(b)))
				}
				conn.CloseWrite()
			}()
		}
	}()
	return d
}

func TestBackendWithACAGetsTLS(t *testing.T) {
	d := startDatastore(t)
	if got := send(t, []*router.Backend{{Addr: d.addr, TLSCA: d.ca}}, "ping"); got != "answer to ping" || <-d.got != "ping" {
		t.Fatalf("the client got %q", got)
	}
}

// Whoever has the address without a certificate of the instance gets nothing, and
// there is no try without TLS.
func TestBackendWithAWrongCertificateGetsNothing(t *testing.T) {
	d, other := startDatastore(t), startDatastore(t)
	for name, ca := range map[string]string{"another CA": other.ca, "no certificate": "-----BEGIN"} {
		if got := send(t, []*router.Backend{{Addr: d.addr, TLSCA: ca}}, "secret"); got != "" {
			t.Errorf("%s: the client got %q", name, got)
		}
		select {
		case b := <-d.got:
			if b != "" {
				t.Errorf("%s: the backend got %q", name, b)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: the connection stays open", name)
		}
	}
	// The next backend can still be right. The order is random.
	for range 8 {
		if got := send(t, []*router.Backend{{Addr: d.addr, TLSCA: other.ca}, {Addr: other.addr, TLSCA: other.ca}}, "ping"); got != "answer to ping" {
			t.Errorf("with a second backend: %q", got)
		}
	}
}

// A backend that takes the connection and says nothing must not hold the client.
func TestSilentTLSBackend(t *testing.T) {
	defer func(d time.Duration) { backendTLSTimeout = d }(backendTLSTimeout)
	backendTLSTimeout = 100 * time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	d := startDatastore(t)
	start := time.Now()
	if got := send(t, []*router.Backend{{Addr: ln.Addr().String(), TLSCA: d.ca}}, "ping"); got != "" || time.Since(start) > 5*time.Second {
		t.Fatalf("%q after %s", got, time.Since(start))
	}
}

// The events of the router must not carry a CA to every reader.
func TestBackendCAIsNotInEvents(t *testing.T) {
	b, err := json.Marshal(&router.StreamEvent{Backend: &router.Backend{Addr: "a", TLSCA: "the ca"}})
	if err != nil || strings.Contains(string(b), "the ca") {
		t.Fatalf("%s %v", b, err)
	}
}
