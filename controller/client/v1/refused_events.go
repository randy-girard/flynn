package v1controller

import (
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// A controller from before NEW-249 lets no user read events, and a role can allow a
// change without the look at it. The client then does the work all the same, and asks
// how far it is.

// refusedPollInterval is how often it asks. Tests shorten it.
var refusedPollInterval = time.Second

// pollScale waits until the jobs of the release are what the scale request asked for.
// before are the active jobs from before the request, or beforeErr says why they are not known.
//
// A change of the tags alone can look complete before the scheduler has moved the jobs.
func (c *Client) pollScale(appID, releaseID string, opts ct.ScaleOptions, before []*ct.Job, beforeErr error) error {
	if eventsRefused(beforeErr) {
		return errors.New("the scale request was accepted, but this credential may not list the jobs of the app, so it is not known when it is complete")
	}
	formation, err := c.GetFormation(appID, releaseID)
	formationRefused := eventsRefused(err)
	procs := opts.Processes
	if procs == nil {
		if err != nil {
			return fmt.Errorf("the scale request was accepted, but it is not known when it is complete: %s", err)
		}
		procs = formation.Processes
	}
	omni := c.omniTypes(appID, releaseID)
	active := make(map[string]*ct.Job, len(before))
	for _, job := range before {
		if job.ReleaseID == releaseID {
			active[job.UUID] = job
		}
	}
	changed := func(job *ct.Job) error {
		if opts.JobEventCallback == nil {
			return nil
		}
		return opts.JobEventCallback(job)
	}
	timeout := time.After(*opts.Timeout)
	tick := time.NewTicker(refusedPollInterval)
	defer tick.Stop()
	for satisfied := 0; satisfied < 2; {
		select {
		case <-tick.C:
		case <-opts.Stop:
			return ct.ErrScalingStopped
		case <-timeout:
			return fmt.Errorf("timed out waiting for scale to complete (waited %.f seconds)", opts.Timeout.Seconds())
		}
		if !formationRefused {
			formation, err = c.GetFormation(appID, releaseID)
			if err != nil && !isNotFound(err) {
				satisfied = 0
				continue
			}
			for typ, n := range procs {
				if formation.Processes[typ] != n { // 0 when there is no formation any more
					return errScaleCancelled
				}
			}
		}
		list, err := c.jobListProbe(appID, ct.ScaleJobListProbeTimeout, c.appJobsActive)
		if err != nil {
			satisfied = 0
			continue
		}
		var jobs []*ct.Job
		listed := make(map[string]bool, len(list))
		for _, job := range list {
			if job.ReleaseID != releaseID {
				continue
			}
			listed[job.UUID] = true
			last := active[job.UUID]
			switch {
			case jobActive(job):
				active[job.UUID] = job
			case last == nil: // from before the request; an older controller lists all jobs
				continue
			default:
				delete(active, job.UUID)
			}
			if last == nil || last.State != job.State {
				if err := changed(job); err != nil {
					return err
				}
			}
			// The scale says nothing about one-off jobs and the other types.
			if _, ok := procs[job.Type]; ok {
				jobs = append(jobs, job)
			}
		}
		for id, job := range active {
			if listed[id] {
				continue
			}
			delete(active, id)
			down := *job
			down.State = ct.JobStateDown
			if err := changed(&down); err != nil {
				return err
			}
		}
		if scaleDone(jobs, c.withoutHosts(procs, omni, formation), omni) {
			satisfied++
		} else {
			satisfied = 0
		}
	}
	return nil
}

var errScaleCancelled = errors.New("scale request cancelled")

// withoutHosts is procs with 0 for each omni type whose tags match no host: the scheduler starts
// none. The tags of a runtime profile are not known here.
func (c *Client) withoutHosts(procs map[string]int, omni map[string]bool, formation *ct.Formation) map[string]int {
	want := make(map[string]int, len(procs))
	for typ, n := range procs {
		want[typ] = n
	}
	for typ, n := range procs {
		if !omni[typ] || n == 0 || formation == nil {
			continue
		}
		hosts, err := c.HostList()
		if err != nil || len(hosts) == 0 {
			break // not known
		}
		if !slices.ContainsFunc(hosts, func(h *ct.HostInfo) bool {
			return !h.Shutdown && ct.PlacementTagsMatchHost(formation.Tags[typ], h.ID, h.Tags)
		}) {
			want[typ] = 0
		}
	}
	return want
}

// scaleDone reports whether exactly the wanted jobs are up, and none is on its way up or down.
// An omni type has that number on each of its hosts.
func scaleDone(jobs []*ct.Job, procs map[string]int, omni map[string]bool) bool {
	up := make(map[string]int)
	hosts := make(map[string]map[string]int)
	for _, job := range jobs {
		if !jobActive(job) {
			continue
		}
		if job.State != ct.JobStateUp {
			return false
		}
		up[job.Type]++
		if hosts[job.Type] == nil {
			hosts[job.Type] = make(map[string]int)
		}
		hosts[job.Type][job.HostID]++
	}
	for typ, n := range procs {
		if !omni[typ] || up[typ] == 0 {
			if up[typ] != n {
				return false
			}
			continue
		}
		for _, onHost := range hosts[typ] {
			if onHost != n {
				return false
			}
		}
	}
	return true
}

func jobActive(job *ct.Job) bool {
	switch job.State {
	case ct.JobStatePending, ct.JobStateBlocked, ct.JobStateStarting, ct.JobStateUp, ct.JobStateStopping:
		return true
	}
	return false
}

// appJobsActive lists the jobs of the app that are not down. All jobs can be 100,000.
func (c *Client) appJobsActive(appID string) ([]*ct.Job, error) {
	var jobs []*ct.Job
	return jobs, c.Get(fmt.Sprintf("/apps/%s/jobs?state=active", appID), &jobs)
}

// omniTypes is the types of the release that run on each host. GET /releases/:id is for
// cluster admins; a user has the release of the app and the list. It is empty when none of
// them can be read.
func (c *Client) omniTypes(appID, releaseID string) map[string]bool {
	release, err := c.GetAppRelease(appID)
	if err != nil || release.ID != releaseID {
		release = &ct.Release{}
		var list []*ct.Release
		if c.Get(fmt.Sprintf("/apps/%s/releases?count=100", appID), &list) == nil {
			for _, r := range list {
				if r.ID == releaseID {
					release = r
				}
			}
		}
	}
	omni := make(map[string]bool)
	for typ, proc := range release.Processes {
		omni[typ] = proc.Omni
	}
	return omni
}

// deploymentGetter reads the deployment again. GET /deployments/:id is for cluster
// admins; a user finds it in the list of the app.
func (c *Client) deploymentGetter(d *ct.Deployment) func() (*ct.Deployment, error) {
	var refused atomic.Bool
	return func() (*ct.Deployment, error) {
		if !refused.Load() {
			dep, err := c.GetDeployment(d.ID)
			if !eventsRefused(err) {
				return dep, err
			}
			refused.Store(true)
		}
		var list []*ct.Deployment
		if err := c.Get(fmt.Sprintf("/apps/%s/deployments?count=20", d.AppID), &list); err != nil {
			return nil, err
		}
		for _, dep := range list {
			if dep.ID == d.ID {
				return dep, nil
			}
		}
		return nil, ct.ErrNotFound
	}
}
