package pluginkit

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A controller that sends the headers and then stops, or nothing at all, does not hold
// the caller for longer than ControllerTimeout.
func TestControllerRequestsEnd(t *testing.T) {
	limit := ControllerTimeout
	defer func() { ControllerTimeout = limit }()
	ControllerTimeout = 200 * time.Millisecond
	for _, headers := range []bool{true, false} {
		hang := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if headers {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
			}
			<-hang
		}))
		t.Setenv("CONTROLLER_URL", srv.URL+"/")
		client, err := NewControllerClient(srv.URL, "key")
		if err != nil {
			t.Fatal(err)
		}
		for name, get := range map[string]func() error{
			"ControllerGET": func() error { return ControllerGET("/cluster/x", &struct{}{}) },
			"the client":    func() error { _, err := client.AppList(); return err },
		} {
			done := make(chan error, 1)
			go func() { done <- get() }()
			select {
			case err := <-done:
				if err == nil {
					t.Errorf("%s, headers %v: no error", name, headers)
				}
			case <-time.After(5 * time.Second):
				t.Errorf("%s, headers %v: waits without a limit", name, headers)
			}
		}
		close(hang)
		srv.Close()
	}
}

func TestControllerGET(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, key, _ := r.BasicAuth(); key != "secret" || r.URL.Path != "/cluster/x" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"mode":"manual"}`))
	}))
	defer srv.Close()
	t.Setenv("CONTROLLER_URL", srv.URL+"/")
	t.Setenv("CONTROLLER_KEY", " secret ")
	var body struct{ Mode string }
	if err := ControllerGET("/cluster/x", &body); err != nil || body.Mode != "manual" {
		t.Errorf("%+v %v", body, err)
	}
	if err := ControllerGET("/cluster/x", nil); err != nil {
		t.Error(err)
	}
	t.Setenv("CONTROLLER_KEY", "other")
	if err := ControllerGET("/cluster/x", &body); err == nil || !strings.Contains(err.Error(), "GET /cluster/x: status 401") {
		t.Error(err)
	}
}
