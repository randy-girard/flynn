package httpclient

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// NEW-44: a stream connect refused with 403 (a tenant token reading the
// app_deletion events) was retried for connectAttempts.Total (15 minutes),
// so `flynn apps:destroy` hung and never sent the DELETE. A 4xx other than
// 408 and 429 is the server's answer, not a transient failure.
func TestResumingStreamDoesNotRetryClientErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		json   bool
	}{
		{http.StatusForbidden, true},
		{http.StatusUnauthorized, true},
		{http.StatusBadRequest, false},
		{http.StatusNotFound, true},
	} {
		var hits int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&hits, 1)
			if tc.json {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				w.Write([]byte(`{"code":"forbidden","message":"this credential is not allowed to read events for this app"}`))
				return
			}
			w.WriteHeader(tc.status)
		}))
		c := &Client{URL: srv.URL, HTTP: srv.Client(), ErrNotFound: errNotFoundForTest}
		done := make(chan error, 1)
		go func() {
			_, err := c.ResumingStream("GET", "/events", make(chan *idEvent))
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%d: stream opened", tc.status)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%d: stream connect still retrying after 3s (%d attempts)", tc.status, atomic.LoadInt32(&hits))
		}
		if n := atomic.LoadInt32(&hits); n != 1 {
			t.Errorf("%d: %d connect attempts, want 1", tc.status, n)
		}
		srv.Close()
	}
}

// 408, 429 and 5xx stay retryable: the stream reconnects and opens.
func TestResumingStreamRetriesTransientStatuses(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		var hits int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if atomic.AddInt32(&hits, 1) == 1 {
				w.WriteHeader(status)
				return
			}
			sseOpen(w, "")
			<-r.Context().Done()
		}))
		c := &Client{URL: srv.URL, HTTP: srv.Client(), ErrNotFound: errNotFoundForTest}
		s, err := c.ResumingStream("GET", "/events", make(chan *idEvent))
		if err != nil {
			t.Errorf("%d: %v", status, err)
		} else {
			s.Close()
		}
		if n := atomic.LoadInt32(&hits); n < 2 {
			t.Errorf("%d: %d attempts, want a retry", status, n)
		}
		srv.Close()
	}
}

var errNotFoundForTest = &notFoundForTest{}

type notFoundForTest struct{}

func (*notFoundForTest) Error() string { return "not found" }
