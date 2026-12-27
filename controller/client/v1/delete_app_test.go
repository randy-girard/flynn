package v1controller

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// fakeDeleteController answers the requests DeleteApp makes. A tenant token
// may not read app_deletion events (403), DELETE enqueues the deletion,
// and GET /apps/:id answers the app until gone() says it is deleted.
type fakeDeleteController struct {
	mu      sync.Mutex
	deletes int
	gets    int
	meta    map[string]string
	gone    func(gets int) bool
	// goneForbidden answers a deleted app with 403, as the controller does
	// for a tenant: the grant went away with the app.
	goneForbidden bool
}

func (f *fakeDeleteController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/events":
		httphelper.Error(w, httphelper.JSONError{Code: httphelper.ForbiddenErrorCode, Message: "this credential is not allowed to read events for this app"})
	case r.Method == http.MethodDelete && r.URL.Path == "/apps/app-a":
		f.deletes++
		w.WriteHeader(200)
	case r.Method == http.MethodGet && (r.URL.Path == "/apps/app-a" || r.URL.Path == "/apps/a1"):
		f.gets++
		if f.deletes > 0 && f.gone != nil && f.gone(f.gets) {
			if f.goneForbidden {
				httphelper.Error(w, httphelper.JSONError{Code: httphelper.ForbiddenErrorCode, Message: "this credential is not allowed to perform this operation on the controller"})
				return
			}
			httphelper.ObjectNotFoundError(w, "app not found")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(&ct.App{ID: "a1", Name: "app-a", Meta: f.meta})
	default:
		http.NotFound(w, r)
	}
}

func deleteTestClient(srv *httptest.Server) *Client {
	return &Client{Client: &httpclient.Client{URL: srv.URL, Key: "k", HTTP: srv.Client(), ErrNotFound: ct.ErrNotFound}}
}

// NEW-44: a tenant's `flynn apps:destroy` hung forever: the app_deletion
// stream answered 403, the stream retried it, and the DELETE was never
// sent. DeleteApp now sends the DELETE and polls the app until it is gone.
func TestDeleteAppDoesNotHangOnForbiddenEventStream(t *testing.T) {
	defer func(d time.Duration) { deletePollInterval = d }(deletePollInterval)
	deletePollInterval = 10 * time.Millisecond
	f := &fakeDeleteController{gone: func(gets int) bool { return gets >= 3 }}
	srv := httptest.NewServer(f)
	defer srv.Close()

	done := make(chan struct{})
	var res *ct.AppDeletion
	var err error
	go func() {
		res, err = deleteTestClient(srv).DeleteApp("app-a")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("DeleteApp still waiting after 5s")
	}
	if err != nil {
		t.Fatalf("DeleteApp: %v", err)
	}
	if f.deletes != 1 {
		t.Fatalf("DELETE sent %d times, want 1", f.deletes)
	}
	if res == nil || res.AppID != "a1" || !res.SummaryUnknown {
		t.Fatalf("result %+v, want app a1 with an unknown summary", res)
	}
}

// A deletion attempt that failed is reported as retrying, not final
// (CORE-33-F1): the worker keeps going and the app is still there.
func TestDeleteAppPollReportsAFailedAttemptAsRetrying(t *testing.T) {
	defer func(d time.Duration) { deletePollInterval = d }(deletePollInterval)
	deletePollInterval = 10 * time.Millisecond
	f := &fakeDeleteController{meta: map[string]string{ct.AppMetaDeletionError: "resource still attached"}}
	srv := httptest.NewServer(f)
	defer srv.Close()

	_, err := deleteTestClient(srv).DeleteApp("app-a")
	var retry *ct.AppDeletionRetryError
	if !errors.As(err, &retry) || retry.Reason != "resource still attached" {
		t.Fatalf("err = %v, want an AppDeletionRetryError", err)
	}
}

// Seen live: once a tenant's app is deleted the controller answers the poll
// with 403 (no grant names a gone app), not 404. That is the app gone.
func TestDeleteAppPollTreatsALostGrantAsDeleted(t *testing.T) {
	defer func(d time.Duration) { deletePollInterval = d }(deletePollInterval)
	deletePollInterval = 10 * time.Millisecond
	f := &fakeDeleteController{gone: func(gets int) bool { return gets >= 2 }, goneForbidden: true}
	srv := httptest.NewServer(f)
	defer srv.Close()
	res, err := deleteTestClient(srv).DeleteApp("app-a")
	if err != nil || res == nil || !res.SummaryUnknown {
		t.Fatalf("res %+v err %v", res, err)
	}
}

// The access of a user goes away with the app, so the stream can end before the event is
// there. The app is gone all the same (NEW-249).
func TestDeleteAppWhenTheStreamEndsWithTheAccess(t *testing.T) {
	defer func(d time.Duration) { deletePollInterval = d }(deletePollInterval)
	deletePollInterval = 10 * time.Millisecond
	f := &fakeDeleteController{gone: func(int) bool { return true }, goneForbidden: true}
	var opened atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/events" || opened.Swap(true) {
			f.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("event: error\ndata: this stream ended because your access changed\n\n"))
	}))
	defer srv.Close()
	res, err := deleteTestClient(srv).DeleteApp("app-a")
	if err != nil || res == nil || !res.SummaryUnknown || f.deletes != 1 {
		t.Fatalf("res %+v err %v, %d DELETEs", res, err, f.deletes)
	}
}
