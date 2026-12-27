package v1controller

import (
	"errors"
	"fmt"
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
// before are the jobs from before the request, or beforeErr says why they are not known.
//
// A change of the tags alone can look complete before the scheduler has moved the jobs.
func (c *Client) pollScale(appID, releaseID string, opts ct.ScaleOptions, before []*ct.Job, beforeErr error) error {
	if eventsRefused(beforeErr) {
		return errors.New("the scale request was accepted, but this credential may not list the jobs of the app, so it is not known when it is complete")
	}
	procs := opts.Processes
	if procs == nil {
		formation, err := c.GetFormation(appID, releaseID)
		if err != nil {
			return fmt.Errorf("the scale request was accepted, but it is not known when it is complete: %s", err)
		}
		procs = formation.Processes
	}
	states := make(map[string]ct.JobState, len(before))
	for _, job := range before {
		states[job.UUID] = job.State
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
		list, err := c.jobListProbe(appID, ct.ScaleJobListProbeTimeout)
		if err != nil {
			continue
		}
		var jobs []*ct.Job
		for _, job := range list {
			if job.ReleaseID != releaseID {
				continue
			}
			if states[job.UUID] != job.State {
				states[job.UUID] = job.State
				if opts.JobEventCallback != nil {
					if err := opts.JobEventCallback(job); err != nil {
						return err
					}
				}
			}
			// The scale says nothing about one-off jobs and the other types.
			if _, ok := procs[job.Type]; ok {
				jobs = append(jobs, job)
			}
		}
		if ct.ScaleSatisfied(jobs, releaseID, procs) {
			satisfied++
		} else {
			satisfied = 0
		}
	}
	return nil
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
