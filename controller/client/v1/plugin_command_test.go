package v1controller

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httpclient"
)

// NEW-92: a login by token without a TLS pin uses a client that waits 10
// seconds for an answer to begin. An account command (pipeline:preview) takes
// minutes and answers at its end.
func TestRunPluginCommandWaits(t *testing.T) {
	const limit = 50 * time.Millisecond
	runs := 0
	refusals := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/plugin-api/pipeline-plugin/cli" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if refusals > 0 {
			refusals--
			w.WriteHeader(503)
			io.WriteString(w, `{"code":"service_unavailable","message":"not listening","retry":true}`)
			return
		}
		runs++
		time.Sleep(4 * limit)
		io.WriteString(w, `{"output":"done\n"}`)
	}))
	defer srv.Close()
	hc := &http.Client{Timeout: limit, Transport: &http.Transport{ResponseHeaderTimeout: limit}}
	c := &Client{Client: &httpclient.Client{URL: srv.URL, HTTP: hc}}

	run := func() {
		t.Helper()
		runs = 0
		res, err := c.RunPluginCommand("pipeline-plugin", &ct.PluginCommand{Args: []string{"list"}})
		if err != nil || res.Output != "done\n" || runs != 1 {
			t.Errorf("%+v %v, %d runs", res, err, runs)
		}
	}
	run()
	// The controller says when nothing was sent to the plugin.
	refusals = 2
	run()
	// Other calls keep the limit.
	if err := c.Post("/plugin-api/pipeline-plugin/cli", nil, nil); err == nil {
		t.Error("Post waited")
	}
}
