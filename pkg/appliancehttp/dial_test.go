package appliancehttp

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// adminServer has the admin port of an engine: with TLS, or plain as in an older image.
func adminServer(t *testing.T, plain bool) (srv *httptest.Server, keys *[]string) {
	t.Helper()
	keys = new([]string)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, key, _ := r.BasicAuth()
		*keys = append(*keys, key)
		io.WriteString(w, map[bool]string{true: "tls", false: "plain"}[r.TLS != nil])
	})
	mint := httptest.NewTLSServer(nil)
	cert := mint.TLS.Certificates[0]
	mint.Close()
	srv = httptest.NewUnstartedServer(h)
	if !plain {
		srv.Listener = TLSListener(srv.Listener, cert)
		srv.Config.Handler = RequireTLS(h)
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, keys
}

func TestDialAdmin(t *testing.T) {
	refused := errors.New("not its certificate")
	for name, c := range map[string]struct {
		plain, old bool
		check, get error
		want, err  string
	}{
		"TLS":                                     {want: "tls"},
		"TLS, and the instance could be older":    {old: true, want: "tls"},
		"an older image":                          {plain: true, old: true, want: "plain"},
		"plain HTTP where there must be TLS":      {plain: true, err: "takes no TLS"},
		"another certificate":                     {check: refused, err: refused.Error()},
		"another certificate, could be older":     {old: true, check: refused, err: refused.Error()},
		"no settings for this host":               {get: refused, err: refused.Error()},
		"no settings for this host, plain server": {plain: true, old: true, get: refused, err: refused.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			srv, keys := adminServer(t, c.plain)
			var hosts []string
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DialTLSContext: DialAdmin(func(host string) (*tls.Config, bool, error) {
				hosts = append(hosts, host)
				return &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(tls.ConnectionState) error { return c.check }}, c.old, c.get
			})}}
			defer client.CloseIdleConnections()
			req, _ := http.NewRequest("GET", "https://"+srv.Listener.Addr().String()+"/x", nil)
			req.SetBasicAuth("", "key")
			res, err := client.Do(req)
			got := ""
			if err == nil {
				b, _ := io.ReadAll(res.Body)
				res.Body.Close()
				got = string(b)
			}
			if got != c.want || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q %v", got, err)
			}
			if len(hosts) != 1 || hosts[0] != "127.0.0.1" {
				t.Errorf("asked for %q", hosts)
			}
			if want := map[bool]int{true: 1, false: 0}[c.err == ""]; len(*keys) != want {
				t.Errorf("the server saw the key %d times", len(*keys))
			}
		})
	}
}

// A server that takes the connection and says nothing must not hold up a request that has no
// time limit of its own, like one that carries records.
func TestDialAdminEndsTheWaitForTLS(t *testing.T) {
	defer func(d time.Duration) { handshakeTimeout = d }(handshakeTimeout)
	handshakeTimeout = 50 * time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan error, 1)
	go func() {
		_, err := DialAdmin(func(string) (*tls.Config, bool, error) { return &tls.Config{InsecureSkipVerify: true}, true, nil })(t.Context(), "tcp", ln.Addr().String())
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("connected")
		}
	case <-time.After(5 * time.Second):
		t.Error("still waits")
	}
}
