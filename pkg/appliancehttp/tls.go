package appliancehttp

import (
	"crypto/tls"
	"net"
	"net/http"
	"time"

	"github.com/randy-girard/flynn/pkg/httphelper"
)

// firstByteTimeout is how long a client can take to say what it speaks.
var firstByteTimeout = 10 * time.Second

// acceptPause is the wait after an error like "too many open files".
const acceptPause = 50 * time.Millisecond

// TLSListener takes connections with and without TLS from ln. The admin port of an engine
// has both: the health check comes without, and so does an engine of an older image that
// copies from this one. http.Request.TLS is nil for those (RequireTLS).
//
// The server speaks HTTP/1.1 only.
func TLSListener(ln net.Listener, cert tls.Certificate) net.Listener {
	l := &tlsListener{
		Listener: ln,
		config:   &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		conns:    make(chan net.Conn), closed: make(chan struct{}),
		firstByte: firstByteTimeout,
	}
	go l.run()
	return l
}

type tlsListener struct {
	net.Listener
	config *tls.Config
	conns  chan net.Conn
	closed chan struct{} // no more connections, for the reason in err
	err    error
	// firstByte is firstByteTimeout.
	firstByte time.Duration
}

func (l *tlsListener) run() {
	for {
		conn, err := l.Listener.Accept()
		if ne, ok := err.(net.Error); ok && ne.Temporary() { // as http.Server does
			time.Sleep(acceptPause)
			continue
		}
		if err != nil {
			l.err = err
			close(l.closed)
			return
		}
		go l.sort(conn)
	}
}

// sort waits for the first byte of conn, which is 22 for a TLS handshake and a letter for
// HTTP. Each connection does that for itself, so that a silent one holds up no other.
func (l *tlsListener) sort(conn net.Conn) {
	first := make([]byte, 1)
	conn.SetReadDeadline(time.Now().Add(l.firstByte))
	if _, err := conn.Read(first); err != nil {
		conn.Close()
		return
	}
	conn.SetReadDeadline(time.Time{})
	var out net.Conn = &readConn{Conn: conn, first: first}
	if first[0] == 22 {
		out = tls.Server(out, l.config)
	}
	select {
	case l.conns <- out:
	case <-l.closed:
		conn.Close()
	}
}

func (l *tlsListener) Accept() (net.Conn, error) {
	select {
	case <-l.closed:
		return nil, l.err
	default:
	}
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, l.err
	}
}

// readConn gives back the byte that was read.
type readConn struct {
	net.Conn
	first []byte
}

func (c *readConn) Read(b []byte) (int, error) {
	if len(c.first) > 0 && len(b) > 0 {
		n := copy(b, c.first)
		c.first = c.first[n:]
		return n, nil
	}
	return c.Conn.Read(b)
}

// RequireTLS serves h over TLS only. Without it there is the health check and nothing
// else, whatever key the request has.
func RequireTLS(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil && !PublicStatusPath(r.URL.Path) {
			httphelper.JSON(w, http.StatusForbidden, httphelper.JSONError{
				Code: httphelper.ForbiddenErrorCode, Message: "this port needs TLS",
			})
			return
		}
		h.ServeHTTP(w, r)
	})
}
