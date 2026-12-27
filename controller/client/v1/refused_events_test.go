package v1controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// olderController lets no user read events (before NEW-249). Its GET /deployments/:id
// is for cluster admins, and the lists are for users with the permission.
type olderController struct {
	t           *testing.T
	mu          sync.Mutex
	calls       []string
	jobs        [][]*ct.Job // one answer after the other; the last one stays
	deployments [][]*ct.Deployment
	noLists     bool
}

func (o *olderController) called(call string) (n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, c := range o.calls {
		if c == call {
			n++
		}
	}
	return n
}

func (o *olderController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()
	call := r.Method + " " + r.URL.Path
	o.calls = append(o.calls, call)
	refuse := func() {
		httphelper.Error(w, httphelper.JSONError{Code: httphelper.ForbiddenErrorCode, Message: "not allowed"})
	}
	switch call {
	case "DELETE /apps/a1/releases/r1":
		w.WriteHeader(200)
	case "PUT /apps/a1/scale/r1":
		var req ct.ScaleRequest
		json.NewDecoder(r.Body).Decode(&req)
		req.ID = "s1"
		httphelper.JSON(w, 200, &req)
	case "GET /apps/a1/formations/r1":
		httphelper.JSON(w, 200, &ct.Formation{AppID: "a1", ReleaseID: "r1", Processes: map[string]int{"web": 2}})
	case "POST /apps/a1/deploy":
		httphelper.JSON(w, 200, &ct.Deployment{ID: "d2", AppID: "a1", NewReleaseID: "r1", Status: "pending"})
	case "GET /apps/a1/jobs":
		if o.noLists {
			refuse()
			return
		}
		httphelper.JSON(w, 200, o.jobs[0])
		if len(o.jobs) > 1 {
			o.jobs = o.jobs[1:]
		}
	case "GET /apps/a1/deployments":
		if o.noLists {
			refuse()
			return
		}
		httphelper.JSON(w, 200, o.deployments[0])
		if len(o.deployments) > 1 {
			o.deployments = o.deployments[1:]
		}
	default: // GET /events, GET /deployments/d2
		refuse()
	}
}

func (o *olderController) run(do func(c *Client) error) error {
	o.t.Helper()
	defer func(d time.Duration) { refusedPollInterval = d }(refusedPollInterval)
	refusedPollInterval = 5 * time.Millisecond
	srv := httptest.NewServer(o)
	defer srv.Close()
	done := make(chan error, 1)
	go func() { done <- do(deleteTestClient(srv)) }()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		o.t.Fatal("no answer after 10s")
		return nil
	}
}

func TestDeleteReleaseWithoutItsEvent(t *testing.T) {
	o := &olderController{t: t}
	var res *ct.ReleaseDeletion
	err := o.run(func(c *Client) (err error) { res, err = c.DeleteRelease("a1", "r1"); return })
	if err != nil {
		t.Fatal(err)
	}
	if n := o.called("DELETE /apps/a1/releases/r1"); n != 1 {
		t.Fatalf("%d DELETEs, want 1", n)
	}
	if res.AppID != "a1" || res.ReleaseID != "r1" || !res.SummaryUnknown {
		t.Fatalf("got %+v", res)
	}
}

func job(id, typ, release string, state ct.JobState) *ct.Job {
	return &ct.Job{UUID: id, Type: typ, ReleaseID: release, State: state}
}

func TestScaleWithoutTheEvents(t *testing.T) {
	up, starting := ct.JobStateUp, ct.JobStateStarting
	run := job("run", "", "r1", up)        // a one-off does not belong to the scale
	worker := job("w", "worker", "r1", up) // nor does a type that is not named
	jobs := func(more ...*ct.Job) []*ct.Job {
		return append([]*ct.Job{run, worker, job("1", "web", "r1", up)}, more...)
	}
	for _, tc := range []struct {
		name string
		opts ct.ScaleOptions
	}{
		{"processes", ct.ScaleOptions{Processes: map[string]int{"web": 2}}},
		{"tags only", ct.ScaleOptions{Tags: map[string]map[string]string{"web": {"disk": "ssd"}}}},
	} {
		o := &olderController{t: t, jobs: [][]*ct.Job{
			jobs(job("other", "web", "r0", starting)),
			jobs(job("other", "web", "r0", up)), // nor does another release
			jobs(job("2", "web", "r1", starting)),
			jobs(job("2", "web", "r1", up)), // up for a moment only
			jobs(job("2", "web", "r1", ct.JobStateDown)),
			jobs(job("3", "web", "r1", up)),
		}}
		var seen []string
		tc.opts.JobEventCallback = func(j *ct.Job) error {
			seen = append(seen, j.UUID+" "+string(j.State))
			return nil
		}
		asked := false
		tc.opts.ScaleRequestCallback = func(req *ct.ScaleRequest) { asked = req.ID == "s1" }
		if err := o.run(func(c *Client) error { return c.ScaleAppRelease("a1", "r1", tc.opts) }); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if n := o.called("PUT /apps/a1/scale/r1"); n != 1 || !asked {
			t.Fatalf("%s: %d scale requests, callback %v", tc.name, n, asked)
		}
		if got := strings.Join(seen, ", "); got != "2 starting, 2 up, 2 down, 3 up" {
			t.Fatalf("%s: job events %q", tc.name, got)
		}
	}
}

func TestScaleWithoutTheEventsTimesOut(t *testing.T) {
	timeout := 100 * time.Millisecond
	o := &olderController{t: t, jobs: [][]*ct.Job{{job("1", "web", "r1", ct.JobStateUp)}}}
	err := o.run(func(c *Client) error {
		return c.ScaleAppRelease("a1", "r1", ct.ScaleOptions{Processes: map[string]int{"web": 2}, Timeout: &timeout})
	})
	if err == nil || !strings.Contains(err.Error(), "timed out waiting for scale") {
		t.Fatalf("err = %v", err)
	}
}

func TestDeployWithoutTheEvents(t *testing.T) {
	now := time.Now()
	list := func(status string, finished *time.Time) []*ct.Deployment {
		return []*ct.Deployment{{ID: "d2", AppID: "a1", Status: status, FinishedAt: finished}, {ID: "d1", AppID: "a1", Status: "failed", FinishedAt: &now}}
	}
	for _, tc := range []struct{ status, want string }{{"complete", ""}, {"failed", "deployment failed"}} {
		o := &olderController{t: t, deployments: [][]*ct.Deployment{list("pending", nil), list("running", nil), list(tc.status, &now)}}
		err := o.run(func(c *Client) error { return c.DeployAppRelease("a1", "r1", nil) })
		if got := errText(err); got != tc.want {
			t.Fatalf("%s: %q, want %q", tc.status, got, tc.want)
		}
		if n := o.called("POST /apps/a1/deploy"); n != 1 {
			t.Fatalf("%d deployments, want 1", n)
		}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// A role can allow the work and not the look at it. The error has to say that the work
// was accepted, and there must be one.
func TestWorkThatCannotBeFollowed(t *testing.T) {
	o := &olderController{t: t, noLists: true}
	err := o.run(func(c *Client) error {
		return c.ScaleAppRelease("a1", "r1", ct.ScaleOptions{Processes: map[string]int{"web": 2}})
	})
	if !strings.Contains(errText(err), "the scale request was accepted") {
		t.Fatalf("scale: %v", err)
	}
	err = o.run(func(c *Client) error { return c.DeployAppRelease("a1", "r1", nil) })
	if !strings.Contains(errText(err), "the deployment was started") {
		t.Fatalf("deploy: %v", err)
	}
}
