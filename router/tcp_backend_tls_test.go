package main

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	. "github.com/flynn/go-check"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/certgen"
	router "github.com/randy-girard/flynn/router/types"
)

// Only a route that ends the TLS of the client connects with TLS. With passthrough the
// client itself speaks TLS to the instance. A route that is to end TLS and has no
// certificate yet takes connections without TLS; these must not get to an instance that
// refuses them.
func TestOnlyATerminatedRouteConnectsWithTLS(t *testing.T) {
	instances := func() []*discoverd.Instance {
		return []*discoverd.Instance{
			{Addr: "10.0.0.1:9440", Meta: map[string]string{"FLYNN_APP_NAME": "db", "FLYNN_JOB_ID": "j", "flynn-tls-ca": "the ca"}},
			{Addr: "10.0.0.2:9000"},
		}
	}
	for name, c := range map[string]struct {
		config *tls.Config
		mode   string
		want   string
	}{
		"terminate":                       {&tls.Config{}, router.TLSModeTerminate, "the ca"},
		"terminate without a certificate": {nil, router.TLSModeTerminate, ""},
		"passthrough":                     {nil, router.TLSModePassthrough, ""},
	} {
		r := &tcpRoute{TCPRoute: &router.TCPRoute{Service: "db", TLSMode: c.mode}, tlsConfig: c.config}
		got := r.backends(instances)()
		if len(got) != 2 || got[0].TLSCA != c.want || got[1].TLSCA != "" {
			t.Errorf("%s: %+v", name, got)
			continue
		}
		if got[0].Addr != "10.0.0.1:9440" || got[0].App != "db" || got[0].JobID != "j" || got[0].Service != "db" {
			t.Errorf("%s: %+v", name, got[0])
		}
	}
}

func (s *S) TestTCPTLSTerminateToATLSBackend(c *C) {
	ca, err := certgen.Generate(certgen.Params{IsCA: true})
	c.Assert(err, IsNil)
	server, err := certgen.Generate(certgen.Params{Hosts: []string{"db.discoverd"}, CA: ca})
	c.Assert(err, IsNil)
	pair, err := tls.X509KeyPair([]byte(server.PEM), []byte(server.KeyPEM))
	c.Assert(err, IsNil)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{pair}})
	c.Assert(err, IsNil)
	srv := &TCPTestServer{prefix: "tls-ok", l: ln, Addr: ln.Addr().String()}
	go srv.Serve()
	defer srv.Close()

	l := s.newTCPListener(c)
	defer l.Close()
	port := allocatePort()
	front, err := certgen.Generate(certgen.Params{Hosts: []string{"db.example.com"}, CA: ca})
	c.Assert(err, IsNil)
	wait := waitForEvent(c, l, "set", "")
	s.store.add(router.TCPRoute{
		Service: "tls-backend", Port: port, Domain: "db.example.com", TLSMode: router.TLSModeTerminate,
		Certificate: &router.Certificate{Cert: front.PEM, Key: front.KeyPEM},
	}.ToRoute())
	wait()

	hb, err := l.discoverd.(*discoverdWrapper).discoverdClient.(*discoverd.Client).AddServiceAndRegisterInstance("tls-backend",
		&discoverd.Instance{Addr: srv.Addr, Meta: map[string]string{"flynn-tls-ca": ca.PEM}})
	c.Assert(err, IsNil)
	defer hb.Close()

	var got string
	for deadline := time.Now().Add(10 * time.Second); got == "" && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", fmt.Sprintf("127.0.0.1:%d", port), &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			continue
		}
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		conn.Write([]byte("ping"))
		conn.CloseWrite()
		b, _ := io.ReadAll(conn)
		conn.Close()
		got = string(b)
	}
	c.Assert(got, Equals, "tls-okping")
}
