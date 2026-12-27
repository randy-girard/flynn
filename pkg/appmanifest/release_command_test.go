package appmanifest

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

// jobsClient is a controller that keeps the first job of each key.
type jobsClient struct {
	controller.Client
	jobs  []*ct.Job
	byKey map[string]*ct.Job
	ran   []*ct.NewJob
	// lost is an error that the caller gets although the job was started.
	lost error
	// old is a controller from before the keys.
	old bool
	// end is what becomes of a job that is asked for.
	end func(*ct.Job)
}

func (c *jobsClient) GetApp(string) (*ct.App, error)    { return &ct.App{DeployTimeout: 3}, nil }
func (c *jobsClient) JobList(string) ([]*ct.Job, error) { return c.jobs, nil }
func (c *jobsClient) GetJob(_, id string) (*ct.Job, error) {
	for _, j := range c.jobs {
		if j.ID == id {
			c.end(j)
			return j, nil
		}
	}
	return nil, controller.ErrNotFound
}

func (c *jobsClient) RunJobDetached(_ string, req *ct.NewJob) (*ct.Job, error) {
	if req.IdempotencyKey != "" {
		if c.old {
			return nil, controller.ErrNotFound
		}
		if j := c.byKey[req.IdempotencyKey]; j != nil {
			return j, nil
		}
	}
	j := &ct.Job{ID: string(rune('a' + len(c.ran))), ReleaseID: req.ReleaseID, Type: req.Type, State: ct.JobStateUp}
	c.ran, c.jobs = append(c.ran, req), append(c.jobs, j)
	if req.IdempotencyKey != "" {
		if c.byKey == nil {
			c.byKey = map[string]*ct.Job{}
		}
		c.byKey[req.IdempotencyKey] = j
	}
	if err := c.lost; err != nil {
		c.lost = nil
		return nil, err
	}
	return j, nil
}

func ends(status int32) func(*ct.Job) {
	return func(j *ct.Job) { j.State, j.ExitStatus = ct.JobStateDown, &status }
}

func migration() *ct.Release {
	return &ct.Release{ID: "rel-1", Processes: map[string]ct.ProcessType{ct.ProcessTypeRelease: {Args: []string{"migrate"}}}}
}

// EDGE-127: what a second blueprint:apply does about the release command of the first one.
func TestTheReleaseCommandOfABlueprintRunsOnce(t *testing.T) {
	c := &jobsClient{lost: errors.New("timeout"), end: func(*ct.Job) {}}
	run := func() (string, error) {
		var out bytes.Buffer
		err := controllerBackend{client: c, log: &out}.RunRelease("app", migration())
		return out.String(), err
	}
	if _, err := run(); err == nil {
		t.Fatal("no error for a request without an answer")
	}

	// The job list can be behind the request.
	started := c.jobs
	c.jobs = nil
	c.end = ends(0)
	c.jobs = append(c.jobs, &ct.Job{ID: "other", ReleaseID: "rel-0", Type: ct.ProcessTypeRelease, State: ct.JobStateDown})
	list := c.jobs
	c.jobs = append(started, list...)
	hidden := &hiddenJobs{jobsClient: c, list: list}
	var out bytes.Buffer
	if err := (controllerBackend{client: hidden, log: &out}).RunRelease("app", migration()); err != nil || len(c.ran) != 1 {
		t.Fatalf("%d runs, err %v", len(c.ran), err)
	}

	// It shows the job as running.
	c.jobs[0].State, c.jobs[0].ExitStatus = ct.JobStateUp, nil
	c.byKey = nil
	if text, err := run(); err != nil || len(c.ran) != 1 || !strings.Contains(text, "Release command complete") {
		t.Fatalf("%d runs, err %v: %s", len(c.ran), err, text)
	}

	// It is done.
	if _, err := run(); err != nil || len(c.ran) != 1 {
		t.Fatalf("%d runs, err %v", len(c.ran), err)
	}
}

type hiddenJobs struct {
	*jobsClient
	list []*ct.Job
}

func (c *hiddenJobs) JobList(string) ([]*ct.Job, error) { return c.list, nil }

// A command that failed runs again with the next blueprint:apply.
func TestAFailedReleaseCommandRunsAgain(t *testing.T) {
	c := &jobsClient{end: ends(1)}
	b := controllerBackend{client: c}
	for i := 1; i <= 2; i++ {
		if err := b.RunRelease("app", migration()); err == nil || len(c.ran) != i {
			t.Fatalf("%d runs, err %v", len(c.ran), err)
		}
	}
	c.end = ends(0)
	if err := b.RunRelease("app", migration()); err != nil || len(c.ran) != 3 {
		t.Fatalf("%d runs, err %v", len(c.ran), err)
	}
}

func TestAReleaseCommandWithoutAnExitStatus(t *testing.T) {
	noExit := releaseNoExitGrace
	releaseNoExitGrace = 1500 * time.Millisecond
	t.Cleanup(func() { releaseNoExitGrace = noExit })

	// Its host was lost: nobody knows.
	c := &jobsClient{end: func(j *ct.Job) { j.State = ct.JobStateDown }}
	b := controllerBackend{client: c}
	if err := b.RunRelease("app", migration()); err == nil || !strings.Contains(err.Error(), "outcome is unknown") {
		t.Errorf("err %v", err)
	}
	now := time.Now()
	c.jobs[0].UpdatedAt = &now
	if err := b.RunRelease("app", migration()); err == nil || len(c.ran) != 1 {
		t.Errorf("%d runs, err %v: the command can still run there", len(c.ran), err)
	}
	long := now.Add(-time.Hour)
	c.jobs[0].UpdatedAt = &long
	c.end = ends(0)
	if err := b.RunRelease("app", migration()); err != nil || len(c.ran) != 2 {
		t.Errorf("%d runs, err %v", len(c.ran), err)
	}

	// The host comes back in time.
	asked := 0
	c = &jobsClient{end: func(j *ct.Job) {
		if j.State = ct.JobStateDown; asked > 0 {
			ends(0)(j)
		}
		asked++
	}}
	if err := (controllerBackend{client: c}).RunRelease("app", migration()); err != nil {
		t.Errorf("err %v", err)
	}
}

// The CLI can be newer than the controller.
func TestAReleaseCommandOnAnOlderController(t *testing.T) {
	c := &jobsClient{old: true, end: ends(0)}
	if err := (controllerBackend{client: c}).RunRelease("app", migration()); err != nil || len(c.ran) != 1 || c.ran[0].IdempotencyKey != "" {
		t.Fatalf("%d runs, err %v", len(c.ran), err)
	}
}
