package main

import (
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/random"
)

// A host says that a starting job waits for image layers. The controller gets each new
// report, so that a client does not take a slow image for a stuck start (CORE-101).
func TestReportsOfImageLayersArePersisted(t *testing.T) {
	at := func(sec int) *time.Time {
		v := time.Date(2026, 12, 28, 5, 0, sec, 0, time.UTC)
		return &v
	}
	for _, leader := range []bool{true, false} {
		s, _ := edge34Scheduler(t, leader)
		s.controllerPersist = make(chan interface{}, 100)
		uuid := random.UUID()
		event := func(typ host.JobEventType, status host.JobStatus, layersAt *time.Time) []*ct.Job {
			s.HandleJobEvent(&host.Event{Event: typ, JobID: "h1-" + uuid, Job: &host.ActiveJob{
				HostID: "h1", Status: status, LayersAt: layersAt,
				Job: &host.Job{ID: "h1-" + uuid, Metadata: map[string]string{
					"flynn-controller.app": "app", "flynn-controller.release": "rel", "flynn-controller.type": "web",
				}},
			}})
			var out []*ct.Job
			for len(s.controllerPersist) > 0 {
				if job, ok := (<-s.controllerPersist).(*ct.Job); ok {
					out = append(out, job)
				}
			}
			return out
		}
		want := func(step string, got []*ct.Job, state ct.JobState, layersAt *time.Time) {
			t.Helper()
			if !leader {
				if len(got) != 0 {
					t.Fatalf("%s: a follower stored %d jobs", step, len(got))
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("%s: %d jobs stored, want 1", step, len(got))
			}
			j := got[0]
			if j.State != state || (j.LayersAt == nil) != (layersAt == nil) || layersAt != nil && !j.LayersAt.Equal(*layersAt) {
				t.Fatalf("%s: stored %s with layers at %v, want %s with %v", step, j.State, j.LayersAt, state, layersAt)
			}
		}
		none := func(step string, got []*ct.Job) {
			t.Helper()
			if len(got) != 0 {
				t.Fatalf("%s: %d jobs stored, want none", step, len(got))
			}
		}
		want("start", event(host.JobEventCreate, host.StatusStarting, nil), ct.JobStateStarting, nil)
		want("first report", event(host.JobEventLayers, host.StatusStarting, at(5)), ct.JobStateStarting, at(5))
		want("next report", event(host.JobEventLayers, host.StatusStarting, at(10)), ct.JobStateStarting, at(10))
		// Events of a host can come in another order, and the sync brings the same again.
		none("late report", event(host.JobEventLayers, host.StatusStarting, at(5)))
		none("same report", event(host.JobEventLayers, host.StatusStarting, at(10)))
		if got := s.jobs[uuid].layersAt; got == nil || !got.Equal(*at(10)) {
			t.Fatalf("leader=%v: the scheduler has %v", leader, got)
		}
		want("running", event(host.JobEventStart, host.StatusRunning, at(15)), ct.JobStateUp, at(15))
		none("a report after the start", event(host.JobEventLayers, host.StatusStarting, at(20)))

		// The first event can be a report: one write says both.
		uuid = random.UUID()
		want("report first", event(host.JobEventLayers, host.StatusStarting, at(5)), ct.JobStateStarting, at(5))
	}
}
