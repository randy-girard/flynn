package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/pluginjobtoken"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/plugincaller"
	"github.com/randy-girard/flynn/pkg/random"
)

// NEW-88: kafka, clickhouse and mongodb start maintenance (and scale) only
// on the discoverd leader of their API. /apps/:id/plugin-api-leader/*path
// is the same proxy aimed at leader.<plugin>.discoverd, with the same token
// checks and the same signed caller.
func (s *S) TestPluginAPIProxyLeaderTarget(c *C) {
	f := s.newPluginJobFixture(c)
	seen := make(chan string, 4)
	plugin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, err := plugincaller.FromRequest(r, authKey)
		if err != nil || caller.PluginJob == nil || caller.PluginJob.AppID != f.tenant.ID {
			w.WriteHeader(500)
			return
		}
		seen <- r.Method + " " + r.URL.RequestURI()
		w.WriteHeader(202)
	}))
	defer plugin.Close()
	var leaders []bool
	s.api.pluginAPIBaseFn = func(app *ct.App, leader bool) string {
		c.Assert(app.ID, Equals, f.plugin.ID)
		leaders = append(leaders, leader)
		return plugin.URL
	}
	defer func() { s.api.pluginAPIBaseFn = nil }()

	token, _, err := pluginjobtoken.Mint(s.tokenSigner, f.tenant, f.plugin, cluster.GenerateJobID("host1", random.UUID()), time.Minute)
	c.Assert(err, IsNil)
	code, body := s.pluginProxyReq(c, "POST", "/apps/"+f.tenant.ID+"/plugin-api-leader/cluster/maintenance", token, strings.NewReader(`{"instances":"x"}`))
	c.Assert(code, Equals, 202, Commentf("%s", body))
	c.Assert(<-seen, Equals, "POST /cluster/maintenance")
	code, _ = s.pluginProxyReq(c, "GET", "/apps/"+f.tenant.ID+"/plugin-api/tasks/t1", token, nil)
	c.Assert(code, Equals, 202)
	c.Assert(<-seen, Equals, "GET /tasks/t1")
	c.Assert(leaders, DeepEquals, []bool{true, false})

	// The leader route takes nothing but this app's plugin job token.
	other := s.createTestApp(c, &ct.App{Name: "pj-leader-other-" + random.String(6)})
	for _, tc := range []struct {
		path, token string
		want        int
	}{
		{"/apps/" + other.ID + "/plugin-api-leader/cluster/maintenance", token, 403},
		{"/apps/" + f.tenant.ID + "/plugin-api-leader/cluster/maintenance", "", 401},
		{"/apps/" + f.tenant.ID + "/plugin-api-leader/cluster/maintenance", token + "x", 401},
	} {
		code, body := s.pluginProxyReq(c, "POST", tc.path, tc.token, strings.NewReader(`{}`))
		c.Assert(code, Equals, tc.want, Commentf("%s: %s", tc.path, body))
	}
	req, _ := http.NewRequest("POST", s.srv.URL+"/apps/"+f.tenant.ID+"/plugin-api-leader/cluster/maintenance", strings.NewReader(`{}`))
	req.SetBasicAuth("", authKey)
	res, err := http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	res.Body.Close()
	c.Assert(res.StatusCode, Equals, 403)
	select {
	case r := <-seen:
		c.Fatalf("plugin saw a refused request: %s", r)
	default:
	}
}

func (s *S) TestPluginAPIBaseTargets(c *C) {
	app := &ct.App{Name: "kafka-plugin"}
	api := &controllerAPI{}
	c.Assert(api.pluginAPIBase(app, false), Equals, "http://kafka-plugin.discoverd")
	c.Assert(api.pluginAPIBase(app, true), Equals, "http://leader.kafka-plugin.discoverd")
}

// NEW-88: dumps and restores stream through the proxy. A restore body of
// unknown length reaches the plugin whole, and a dump's first bytes reach
// the job before the plugin has finished writing (no buffering of either
// side in the controller).
func (s *S) TestPluginAPIProxyStreamsLargeBodies(c *C) {
	f := s.newPluginJobFixture(c)
	const size = 48 << 20
	chunk := make([]byte, 1<<20)
	for i := range chunk {
		chunk[i] = byte(i * 7)
	}
	var want [sha256.Size]byte
	{
		h := sha256.New()
		for n := 0; n < size; n += len(chunk) {
			h.Write(chunk)
		}
		copy(want[:], h.Sum(nil))
	}
	uploaded := make(chan string, 1)
	firstRead := make(chan struct{})
	plugin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/restore":
			h := sha256.New()
			n, err := io.Copy(h, r.Body)
			uploaded <- fmt.Sprintf("%d %x %v", n, h.Sum(nil), err)
			w.WriteHeader(200)
		case "/dump":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(200)
			w.Write(chunk)
			w.(http.Flusher).Flush()
			// The rest is written only once the job has read the first
			// chunk: a proxy that buffered the response would deadlock.
			select {
			case <-firstRead:
			case <-time.After(10 * time.Second):
				return
			}
			for n := len(chunk); n < size; n += len(chunk) {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		}
	}))
	defer plugin.Close()
	s.api.pluginAPIBaseFn = func(*ct.App, bool) string { return plugin.URL }
	defer func() { s.api.pluginAPIBaseFn = nil }()
	token, _, err := pluginjobtoken.Mint(s.tokenSigner, f.tenant, f.plugin, cluster.GenerateJobID("host1", random.UUID()), time.Minute)
	c.Assert(err, IsNil)

	// Upload: a pipe, so the request is chunked with no Content-Length.
	pr, pw := io.Pipe()
	go func() {
		for n := 0; n < size; n += len(chunk) {
			if _, err := pw.Write(chunk); err != nil {
				return
			}
		}
		pw.Close()
	}()
	code, body := s.pluginProxyReq(c, "POST", "/apps/"+f.tenant.ID+"/plugin-api/restore", token, pr)
	c.Assert(code, Equals, 200, Commentf("%s", body))
	c.Assert(<-uploaded, Equals, fmt.Sprintf("%d %x <nil>", size, want))

	// Download.
	req, _ := http.NewRequest("GET", s.srv.URL+"/apps/"+f.tenant.ID+"/plugin-api/dump", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	defer res.Body.Close()
	c.Assert(res.StatusCode, Equals, 200)
	first := make([]byte, len(chunk))
	done := make(chan error, 1)
	go func() { _, err := io.ReadFull(res.Body, first); done <- err }()
	select {
	case err := <-done:
		c.Assert(err, IsNil)
	case <-time.After(5 * time.Second):
		c.Fatal("the first dump chunk did not reach the job while the plugin was still writing")
	}
	close(firstRead)
	h := sha256.New()
	h.Write(first)
	n, err := io.Copy(h, res.Body)
	c.Assert(err, IsNil)
	c.Assert(int(n)+len(first), Equals, size)
	c.Assert(fmt.Sprintf("%x", h.Sum(nil)), Equals, fmt.Sprintf("%x", want))
}
