package v1controller

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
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
	formations  []map[string]int // as jobs; web=2 when there is none
	omni        bool             // web runs on each host
	hosts       []*ct.HostInfo
	tags        map[string]map[string]string // of the formation
	jobsFail    bool                         // the list of the jobs answers 500
	history     int                          // requests for all jobs, also those from years ago
	accessEnds  func() error                 // what the deployments answer after the last one of the list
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
		procs := map[string]int{"web": 2}
		if len(o.formations) > 0 {
			procs = o.formations[0]
		}
		if len(o.formations) > 1 {
			o.formations = o.formations[1:]
		}
		httphelper.JSON(w, 200, &ct.Formation{AppID: "a1", ReleaseID: "r1", Processes: procs, Tags: o.tags})
	case "GET /hosts":
		httphelper.JSON(w, 200, o.hosts)
	case "GET /apps/a1/release":
		httphelper.JSON(w, 200, &ct.Release{ID: "r1", Processes: map[string]ct.ProcessType{"web": {Omni: o.omni}, "worker": {}}})
	case "POST /apps/a1/deploy":
		httphelper.JSON(w, 200, &ct.Deployment{ID: "d2", AppID: "a1", NewReleaseID: "r1", Status: "pending"})
	case "GET /apps/a1/jobs":
		if o.noLists {
			refuse()
			return
		}
		if o.jobsFail {
			httphelper.Error(w, errors.New("the database is away"))
			return
		}
		list := o.jobs[0]
		if r.URL.Query().Get("state") == "active" {
			list = slices.DeleteFunc(slices.Clone(list), func(j *ct.Job) bool { return j.State == ct.JobStateDown })
		} else {
			o.history++
		}
		httphelper.JSON(w, 200, list)
		if len(o.jobs) > 1 {
			o.jobs = o.jobs[1:]
		}
	case "GET /apps/a1/deployments":
		if o.noLists {
			refuse()
			return
		}
		if len(o.deployments) == 0 {
			httphelper.Error(w, o.accessEnds())
			return
		}
		httphelper.JSON(w, 200, o.deployments[0])
		if len(o.deployments) > 1 || o.accessEnds != nil {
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

func onHost(j *ct.Job, host string) *ct.Job {
	j.HostID = host
	return j
}

// The end of a scale without the events is the end that the events would say.
func TestScaleWithoutTheEventsIsDone(t *testing.T) {
	up, stopping, down := ct.JobStateUp, ct.JobStateStopping, ct.JobStateDown
	web := func(id, host string, state ct.JobState) *ct.Job { return onHost(job(id, "web", "r1", state), host) }
	for _, tc := range []struct {
		name  string
		omni  bool
		want  int
		jobs  [][]*ct.Job // the first is from before the request
		polls int         // no fewer than these
	}{
		{"one on each host", true, 1, [][]*ct.Job{{}, {web("1", "h1", up), web("2", "h2", up), web("3", "h3", up)}}, 2},
		{"two on each host", true, 2, [][]*ct.Job{
			{web("1", "h1", up), web("2", "h2", up)},
			{web("1", "h1", up), web("2", "h2", up)},
			{web("1", "h1", up), web("2", "h2", up)},
			{web("1", "h1", up), web("2", "h2", up), web("3", "h1", up)},
			{web("1", "h1", up), web("2", "h2", up), web("3", "h1", up), web("4", "h2", up)},
		}, 5},
		{"one less on each host", true, 1, [][]*ct.Job{
			{web("1", "h1", up), web("2", "h1", up), web("3", "h2", up), web("4", "h2", up)},
			{web("1", "h1", up), web("2", "h1", up), web("3", "h2", up), web("4", "h2", up)},
			{web("1", "h1", up), web("2", "h1", up), web("3", "h2", up), web("4", "h2", up)},
			{web("1", "h1", up), web("2", "h1", down), web("3", "h2", up), web("4", "h2", down)},
		}, 4},
		{"down", false, 1, [][]*ct.Job{
			{web("1", "h1", up), web("2", "h2", up)},
			{web("1", "h1", up), web("2", "h2", stopping)},
			{web("1", "h1", up), web("2", "h2", stopping)},
			{web("1", "h1", up), web("2", "h2", stopping)},
			{web("1", "h1", up), web("2", "h2", down)},
		}, 5},
		{"to 0", false, 0, [][]*ct.Job{
			{web("1", "h1", up)},
			{web("1", "h1", stopping)},
			{web("1", "h1", stopping)},
			{web("1", "h1", stopping)},
			{web("1", "h1", down)},
		}, 5},
	} {
		o := &olderController{t: t, omni: tc.omni, jobs: tc.jobs, formations: []map[string]int{{"web": tc.want}}}
		timeout := 2 * time.Second
		err := o.run(func(c *Client) error {
			return c.ScaleAppRelease("a1", "r1", ct.ScaleOptions{Processes: map[string]int{"web": tc.want}, Timeout: &timeout})
		})
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if n := o.called("GET /apps/a1/jobs") - 1; n < tc.polls {
			t.Errorf("%s: complete after %d polls, want %d", tc.name, n, tc.polls)
		}
		if o.history > 0 {
			t.Errorf("%s: %d requests for the jobs of all time", tc.name, o.history)
		}
	}
}

// The scheduler starts nothing for an omni type whose tags match no host, and that is all then.
func TestOmniScaleWithoutTheEventsAndWithoutAHost(t *testing.T) {
	ssd := map[string]string{"disk": "ssd"}
	for name, tc := range map[string]struct {
		omni bool
		host *ct.HostInfo
		want string
	}{
		"no such host":              {true, &ct.HostInfo{ID: "h2", Tags: map[string]string{"disk": "hdd"}}, ""},
		"no such host, not an omni": {false, &ct.HostInfo{ID: "h2"}, "timed out waiting for scale"}, // it waits for one
		"the host is drained":       {true, &ct.HostInfo{ID: "h2", Tags: ssd, Shutdown: true}, ""},
		"the host has no job yet":   {true, &ct.HostInfo{ID: "h2", Tags: ssd}, "timed out waiting for scale"},
		"it is not known, no list":  {true, nil, "timed out waiting for scale"},
	} {
		o := &olderController{t: t, omni: tc.omni, jobs: [][]*ct.Job{{}}, formations: []map[string]int{{"web": 1}}, tags: map[string]map[string]string{"web": ssd}}
		if tc.host != nil {
			o.hosts = []*ct.HostInfo{{ID: "h1"}, tc.host}
		}
		timeout := 300 * time.Millisecond
		err := o.run(func(c *Client) error {
			return c.ScaleAppRelease("a1", "r1", ct.ScaleOptions{Processes: map[string]int{"web": 1}, Timeout: &timeout})
		})
		if err == nil != (tc.want == "") || !strings.Contains(errText(err), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Another scale takes the place of this one. The events say that it was cancelled.
func TestScaleWithoutTheEventsIsCancelled(t *testing.T) {
	for name, opts := range map[string]ct.ScaleOptions{
		"processes": {Processes: map[string]int{"web": 2}},
		"tags only": {Tags: map[string]map[string]string{"web": {"disk": "ssd"}}},
	} {
		o := &olderController{t: t, jobs: [][]*ct.Job{{job("1", "web", "r1", ct.JobStateUp)}}, formations: []map[string]int{{"web": 2}, {"web": 2}, {"web": 1}}}
		timeout := 3 * time.Second
		opts.Timeout = &timeout
		err := o.run(func(c *Client) error { return c.ScaleAppRelease("a1", "r1", opts) })
		if errText(err) != "scale request cancelled" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// No list of jobs is not a list with no jobs.
func TestScaleWithoutTheListOfTheJobs(t *testing.T) {
	timeout := 200 * time.Millisecond
	o := &olderController{t: t, jobsFail: true, formations: []map[string]int{{"web": 0}}}
	err := o.run(func(c *Client) error {
		return c.ScaleAppRelease("a1", "r1", ct.ScaleOptions{Processes: map[string]int{"web": 0}, Timeout: &timeout})
	})
	if !strings.Contains(errText(err), "timed out waiting for scale") {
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

// The access to the app can end while the deployment runs, and the list has the newest
// deployments only. Nobody waits for ever then, and nothing is called complete.
func TestDeployThatCannotBeFollowedToItsEnd(t *testing.T) {
	running := []*ct.Deployment{{ID: "d2", AppID: "a1", Status: "running"}}
	for name, code := range map[string]httphelper.ErrorCode{
		"401": httphelper.UnauthorizedErrorCode,
		"403": httphelper.ForbiddenErrorCode,
		"404": httphelper.ObjectNotFoundErrorCode,
	} {
		o := &olderController{t: t, deployments: [][]*ct.Deployment{running, running, running}, accessEnds: func() error {
			return httphelper.JSONError{Code: code, Message: "gone"}
		}}
		err := o.run(func(c *Client) error { return c.DeployAppRelease("a1", "r1", nil) })
		if !strings.Contains(errText(err), "the deployment was started") {
			t.Errorf("%s: %v", name, err)
		}
	}
	o := &olderController{t: t, deployments: [][]*ct.Deployment{running, running, {{ID: "d3", AppID: "a1", Status: "complete"}}}}
	err := o.run(func(c *Client) error { return c.DeployAppRelease("a1", "r1", nil) })
	if !strings.Contains(errText(err), "the deployment was started") {
		t.Errorf("not in the list: %v", err)
	}

	// One bad answer is not the end: a controller that starts can refuse for a moment.
	now := time.Now()
	n := 0
	o = &olderController{t: t, deployments: [][]*ct.Deployment{running, running}}
	o.accessEnds = func() error {
		if n++; n == 2 {
			o.deployments = [][]*ct.Deployment{{{ID: "d2", AppID: "a1", Status: "complete", FinishedAt: &now}}}
		}
		return httphelper.JSONError{Code: httphelper.UnauthorizedErrorCode, Message: "wait"}
	}
	if err := o.run(func(c *Client) error { return c.DeployAppRelease("a1", "r1", nil) }); err != nil {
		t.Errorf("after two bad answers: %v", err)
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
