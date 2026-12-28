package appliancehttp

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/randy-girard/flynn/pkg/certgen"
	"github.com/randy-girard/flynn/pkg/status"
)

// serveTLS serves h as an engine does, and returns the address and a client that trusts it.
func serveTLS(t *testing.T, h http.Handler) (string, *http.Client) {
	t.Helper()
	ca, err := certgen.NewAuthority("0123456789abcdef0123456789abcdef", "test")
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, err := ca.Issue([]string{"127.0.0.1"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln = TLSListener(ln, pair)
	t.Cleanup(func() { ln.Close() })
	go http.Serve(ln, h)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(ca.PEM))
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: true}
	t.Cleanup(tr.CloseIdleConnections)
	return ln.Addr().String(), &http.Client{Timeout: 10 * time.Second, Transport: tr}
}

func echo(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	fmt.Fprintf(w, "%s %s tls=%v", r.Proto, body, r.TLS != nil)
}

func get(t *testing.T, c *http.Client, url, body string) (int, string) {
	t.Helper()
	res, err := c.Post(url, "text/plain", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(out)
}

// One port serves both: an older peer and the health check do not know TLS. A dump is
// larger than any buffer in between.
func TestTLSListenerServesBothOnOnePort(t *testing.T) {
	addr, client := serveTLS(t, http.HandlerFunc(echo))
	big := strings.Repeat("x", 1<<20)
	// A handler of mariadb writes its answer by hand (Hijack), which HTTP/2 has not.
	if code, out := get(t, client, "https://"+addr+"/", big); code != 200 || out != "HTTP/1.1 "+big+" tls=true" {
		t.Fatalf("TLS: %d, %d bytes", code, len(out))
	}
	if code, out := get(t, client, "http://"+addr+"/", big); code != 200 || out != "HTTP/1.1 "+big+" tls=false" {
		t.Fatalf("no TLS: %d, %d bytes", code, len(out))
	}
}

// Without TLS there is only the health check, with or without a key (DATA-36).
func TestRequireTLS(t *testing.T) {
	addr, client := serveTLS(t, RequireTLS(http.HandlerFunc(echo)))
	for path, want := range map[string]int{status.Path: 200, "/restore": 403, "/": 403, status.Path + "/x": 403} {
		code, out := get(t, client, "http://"+addr+path, "secret")
		if code != want {
			t.Errorf("http %s: %d, want %d", path, code, want)
		}
		if want == 403 && (strings.Contains(out, "secret") || !strings.Contains(out, "TLS")) {
			t.Errorf("http %s: %q does not say that it needs TLS", path, out)
		}
		if code, _ := get(t, client, "https://"+addr+path, ""); code != 200 {
			t.Errorf("https %s: %d", path, code)
		}
	}
}

// A client that connects and says nothing, or speaks something else, holds nobody up.
func TestTLSListenerDoesNotWaitForASilentClient(t *testing.T) {
	addr, client := serveTLS(t, http.HandlerFunc(echo))
	for range 5 {
		silent, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer silent.Close()
	}
	client.Timeout = 3 * time.Second
	if code, _ := get(t, client, "https://"+addr+"/", ""); code != 200 {
		t.Fatalf("%d", code)
	}
}

func TestTLSListenerEndsASilentClient(t *testing.T) {
	was := firstByteTimeout
	firstByteTimeout = 50 * time.Millisecond
	t.Cleanup(func() { firstByteTimeout = was })
	addr, _ := serveTLS(t, http.HandlerFunc(echo))
	silent, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	silent.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := bufio.NewReader(silent).ReadByte(); err != io.EOF {
		t.Fatalf("the connection is not closed: %v", err)
	}
}

func TestTLSListenerCloses(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln = TLSListener(ln, tls.Certificate{})
	done := make(chan error, 1)
	go func() { _, err := ln.Accept(); done <- err }()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Accept returned a connection")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Accept still waits")
	}
	if _, err := ln.Accept(); err == nil {
		t.Fatal("Accept after Close")
	}
}

// flakyListener has no file descriptor left at first, and then a connection.
type flakyListener struct {
	net.Listener
	errs []error
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if len(l.errs) > 0 {
		err := l.errs[0]
		l.errs = l.errs[1:]
		return nil, err
	}
	return l.Listener.Accept()
}

// http.Server goes on after such an error, so the listener under it has to.
func TestTLSListenerSurvivesATemporaryError(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	full := &net.OpError{Op: "accept", Err: syscall.EMFILE}
	ln := TLSListener(&flakyListener{Listener: inner, errs: []error{full, full}}, tls.Certificate{})
	defer ln.Close()
	go http.Serve(ln, http.HandlerFunc(echo))
	if code, _ := get(t, &http.Client{Timeout: 5 * time.Second}, "http://"+ln.Addr().String()+"/", ""); code != 200 {
		t.Fatalf("%d", code)
	}
}

// The limit is for the first byte only: a dump can stop on its way for longer.
func TestTLSListenerLetsAClientPauseLater(t *testing.T) {
	was := firstByteTimeout
	firstByteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { firstByteTimeout = was })
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := TLSListener(inner, tls.Certificate{})
	defer ln.Close()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.Write([]byte("a"))
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	time.AfterFunc(3*firstByteTimeout, func() { client.Write([]byte("b")) })
	got := make([]byte, 2)
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != "ab" {
		t.Fatalf("%q %v", got, err)
	}
}
