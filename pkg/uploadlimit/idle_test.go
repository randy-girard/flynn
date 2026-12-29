package uploadlimit

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/pkg/httphelper"
)

func TestParseDuration(t *testing.T) {
	const def = 60 * time.Second
	for _, c := range []struct {
		in   string
		want time.Duration
		err  bool
	}{
		{"", def, false},
		{"  ", def, false},
		{"0", 0, false},
		{"off", 0, false},
		{"OFF", 0, false},
		{"none", 0, false},
		{"90s", 90 * time.Second, false},
		{"2m", 2 * time.Minute, false},
		{"45", 45 * time.Second, false},
		{"-1s", 0, true},
		{"-5", 0, true},
		{"soon", 0, true},
	} {
		got, err := ParseDuration(c.in, def)
		if (err != nil) != c.err || got != c.want {
			t.Errorf("ParseDuration(%q) = %s, %v; want %s, err=%v", c.in, got, err, c.want, c.err)
		}
	}
}

func TestDurationFromEnvNamesTheSetting(t *testing.T) {
	t.Setenv("E36_IDLE", "soon")
	if _, err := DurationFromEnv("E36_IDLE", time.Second); err == nil || !strings.Contains(err.Error(), "E36_IDLE") {
		t.Fatalf("error does not name the setting: %v", err)
	}
	t.Setenv("E36_IDLE", "")
	if d, err := DurationFromEnv("E36_IDLE", time.Second); err != nil || d != time.Second {
		t.Fatalf("unset = %s, %v; want the default", d, err)
	}
}

// idleServer reads each request body through an IdleBody behind the same
// middleware the services use, and reports what the read ended with.
func idleServer(t *testing.T, timeout time.Duration, after func(w http.ResponseWriter, r *http.Request)) (*httptest.Server, chan error) {
	t.Helper()
	results := make(chan error, 4)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := NewIdleBody(w, r.Body, timeout)
		_, err := io.Copy(io.Discard, body)
		body.Done()
		if body.TimedOut() {
			if !errors.Is(err, ErrIdle) {
				t.Errorf("timed out body returned %v, want ErrIdle", err)
			}
			w.Header().Set("Connection", "close")
			http.Error(w, err.Error(), http.StatusRequestTimeout)
			results <- err
			return
		}
		if after != nil {
			after(w, r)
		}
		results <- err
	})
	srv := httptest.NewUnstartedServer(httphelper.ContextInjector("test", httphelper.NewRequestLogger(h)))
	ApplyServerTimeouts(srv.Config)
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, results
}

func TestIdleBodyCutsStalledBody(t *testing.T) {
	srv, results := idleServer(t, 300*time.Millisecond, nil)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST /x HTTP/1.1\r\nHost: x\r\nContent-Length: 100000\r\n\r\npartial")
	start := time.Now()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("no answer to a stalled body after %s: %s", time.Since(start), err)
	}
	io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("stalled body = %d, want 408", res.StatusCode)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("cut off only after %s", d)
	}
	if _, err := br.ReadByte(); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the connection is still open: %v", err)
	}
	if err := <-results; !errors.Is(err, ErrIdle) {
		t.Fatalf("handler read ended with %v", err)
	}
}

func TestIdleBodyLetsSlowSteadyBodyThrough(t *testing.T) {
	srv, results := idleServer(t, 300*time.Millisecond, nil)
	pr, pw := io.Pipe()
	go func() {
		for i := 0; i < 5; i++ {
			pw.Write([]byte("chunk"))
			time.Sleep(150 * time.Millisecond)
		}
		pw.Close()
	}()
	res, err := http.Post(srv.URL, "text/plain", pr)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("slow but steady body = %d", res.StatusCode)
	}
	if err := <-results; err != nil {
		t.Fatalf("handler read ended with %v", err)
	}
}

// Once the body is read, the work after it (unpacking a layer, a git hook)
// may take longer than the idle timeout. The deadline must not outlive the
// body: the server's background read would hit it and cancel the request.
func TestIdleBodyDeadlineEndsWithTheBody(t *testing.T) {
	const timeout = 200 * time.Millisecond
	canceled := make(chan bool, 1)
	srv, results := idleServer(t, timeout, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			canceled <- true
		case <-time.After(4 * timeout):
			canceled <- false
		}
		w.WriteHeader(200)
	})
	res, err := http.Post(srv.URL, "text/plain", strings.NewReader("whole body"))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if err := <-results; err != nil {
		t.Fatalf("handler read ended with %v", err)
	}
	if <-canceled {
		t.Fatal("the request was canceled after its body was read: the idle deadline outlived the body")
	}
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
}

// Without a connection to set deadlines on (a ResponseRecorder), the body is
// read without one instead of failing.
func TestIdleBodyWithoutDeadlineSupport(t *testing.T) {
	rec := httptest.NewRecorder()
	body := NewIdleBody(rec, io.NopCloser(strings.NewReader("abc")), time.Second)
	b, err := io.ReadAll(body)
	body.Done()
	if err != nil || string(b) != "abc" || body.TimedOut() {
		t.Fatalf("read %q, %v, timed out %v", b, err, body.TimedOut())
	}
}

// pacedBody gives n bytes every pause.
type pacedBody struct {
	n     int
	pause time.Duration
	left  int
}

func (b *pacedBody) Read(p []byte) (int, error) {
	if b.left == 0 {
		return 0, io.EOF
	}
	time.Sleep(b.pause)
	b.left--
	return min(b.n, len(p)), nil
}

func (b *pacedBody) Close() error { return nil }

// CORE-90: a body that sends a byte now and then holds what it has got for ever.
func TestABodyHasAMinimumRate(t *testing.T) {
	const window = 100 * time.Millisecond
	for name, tc := range map[string]struct {
		body *pacedBody
		rate int64
		slow bool
	}{
		"a byte now and then":        {&pacedBody{1, 10 * time.Millisecond, 1000}, 1000, true},
		"fast enough":                {&pacedBody{100, 10 * time.Millisecond, 40}, 1000, false},
		"without a rate":             {&pacedBody{1, 10 * time.Millisecond, 40}, 0, false},
		"a short one ends before it": {&pacedBody{1, 10 * time.Millisecond, 3}, 1000, false},
	} {
		t.Run(name, func(t *testing.T) {
			body := NewIdleBody(httptest.NewRecorder(), tc.body, time.Minute)
			body.MinRate(tc.rate, window)
			start := time.Now()
			_, err := io.Copy(io.Discard, body)
			if errors.Is(err, ErrSlow) != tc.slow || body.TooSlow() != tc.slow || body.TimedOut() || !tc.slow && err != nil {
				t.Errorf("%v, slow %v", err, body.TooSlow())
			}
			if d := time.Since(start); tc.slow && (d < window || d > 20*window) {
				t.Errorf("cut off after %s", d)
			}
		})
	}
}

// What came in one window is no credit for the next.
func TestAFastStartDoesNotPayForATrickle(t *testing.T) {
	first := &pacedBody{1 << 20, 0, 1}
	then := &pacedBody{1, 10 * time.Millisecond, 1000}
	body := NewIdleBody(httptest.NewRecorder(), io.NopCloser(io.MultiReader(first, then)), time.Minute)
	body.MinRate(1000, 100*time.Millisecond)
	n, err := io.Copy(io.Discard, body)
	if !errors.Is(err, ErrSlow) || n > 1<<20 {
		t.Errorf("%d bytes, %v", n, err)
	}
}

func TestNoMinimumRateIsNoLimit(t *testing.T) {
	body := NewIdleBody(httptest.NewRecorder(), &pacedBody{0, 5 * time.Millisecond, 20}, 0)
	body.MinRate(0, 10*time.Millisecond)
	if _, err := io.Copy(io.Discard, body); err != nil || body.Timeout() != 0 {
		t.Errorf("%v, idle timeout %s", err, body.Timeout())
	}
}

// The time between two reads is that of the server.
func TestAServerThatIsBusyIsNoSlowClient(t *testing.T) {
	body := NewIdleBody(httptest.NewRecorder(), &pacedBody{10, 5 * time.Millisecond, 10}, time.Minute)
	body.MinRate(1000, 40*time.Millisecond)
	for p := make([]byte, 100); ; time.Sleep(20 * time.Millisecond) {
		if _, err := body.Read(p); err == io.EOF {
			return
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

func TestASlowBodyIsAnswered(t *testing.T) {
	for name, tc := range map[string]struct {
		idle  time.Duration
		pause time.Duration
	}{
		"a trickle":                         {time.Minute, 20 * time.Millisecond},
		"nothing more, and no idle timeout": {0, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			ended := make(chan error, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := NewIdleBody(w, r.Body, tc.idle)
				defer body.Done()
				body.MinRate(1<<20, 200*time.Millisecond)
				_, err := io.Copy(io.Discard, body)
				ended <- err
				w.Header().Set("Connection", "close")
				w.WriteHeader(http.StatusRequestTimeout)
			}))
			defer srv.Close()
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "POST /x HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\nx")
			stop := make(chan struct{})
			defer close(stop)
			go func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(tc.pause):
						conn.Write([]byte("x"))
					}
				}
			}()
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			br := bufio.NewReader(conn)
			res, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if err := <-ended; !errors.Is(err, ErrSlow) || res.StatusCode != http.StatusRequestTimeout {
				t.Errorf("%v, answer %d", err, res.StatusCode)
			}
			// The server does not wait for the rest of the body.
			if _, err := br.ReadByte(); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("the connection is still open: %v", err)
			}
		})
	}
}

func TestApplyServerTimeouts(t *testing.T) {
	s := &http.Server{}
	ApplyServerTimeouts(s)
	if s.ReadHeaderTimeout != ReadHeaderTimeout || s.IdleTimeout != ConnIdleTimeout {
		t.Fatalf("timeouts = %s/%s", s.ReadHeaderTimeout, s.IdleTimeout)
	}
	if s.ReadTimeout != 0 || s.WriteTimeout != 0 {
		t.Fatal("a whole-request timeout would cut off large uploads")
	}
}
