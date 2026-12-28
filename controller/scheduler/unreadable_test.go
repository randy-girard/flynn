package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
)

type markingController struct {
	*testutils.FakeControllerClient
	marks bool
	sinks []*ct.Sink
}

func (c *markingController) MarkUnreadable()                { c.marks = true }
func (c *markingController) ListSinks() ([]*ct.Sink, error) { return c.sinks, nil }

// CORE-112: the controller lists a formation whose secrets it cannot read without them. What the
// scheduler knows of it stays, and what it does not know is not started without its secrets.
func TestAFormationThatCannotBeRead(t *testing.T) {
	s := newSyncTestScheduler()
	cc := &markingController{FakeControllerClient: testutils.NewFakeControllerClient()}
	if NewScheduler(newTestCluster(nil), cc, newFakeDiscoverd(true), s.logger); !cc.marks {
		t.Error("the scheduler does not ask for the formations that cannot be read")
	}
	updated := time.Now()
	formation := func(app string, n int, env map[string]string, allow []string, unreadable string) *ct.ExpandedFormation {
		return &ct.ExpandedFormation{
			App:            &ct.App{ID: app, Name: app},
			Release:        &ct.Release{ID: "r1", Env: env, Processes: map[string]ct.ProcessType{"web": {Service: app + "-web"}}},
			Processes:      map[string]int{"web": n},
			UpdatedAt:      updated,
			DiscoverdAllow: allow,
			Unreadable:     unreadable,
		}
	}
	env := map[string]string{"TOKEN": "t"}
	sync := func(list ...*ct.ExpandedFormation) {
		s.applyFormationFetch(formationFetch{seq: s.formationSeq, formations: list}, 0)
	}
	sync(formation("broken", 1, env, []string{"redis"}, ""))
	job := &Job{ID: "j1", AppID: "new", ReleaseID: "r1", Type: "web", State: JobStateRunning}
	newKey := utils.FormationKey{AppID: "new", ReleaseID: "r1"}
	s.formationlessJobs[newKey] = map[string]*Job{job.ID: job}

	const reason = "cannot decrypt releases.env of row r1"
	check := func(what string, n int) {
		t.Helper()
		f := s.formations.Get("broken", "r1")
		if f.GetProcesses()["web"] != n || !maps.Equal(f.Release.Env, env) || !slices.Equal(f.DiscoverdAllow, []string{"redis"}) {
			t.Errorf("%s: %v with %v and %v, want %d", what, f.GetProcesses(), f.Release.Env, f.DiscoverdAllow, n)
		}
		if f := s.formations.Get("new", "r1"); f != nil {
			t.Errorf("%s: the scheduler starts jobs without the env: %+v", what, f)
		}
		if s.formationlessJobs[newKey][job.ID] != job || job.Formation != nil {
			t.Errorf("%s: the running job of the other formation is not left alone", what)
		}
		if s.formations.Get("good", "r1").GetProcesses()["web"] != 1 {
			t.Errorf("%s: the good app does not run", what)
		}
	}
	good := formation("good", 1, env, []string{}, "")
	sync(formation("broken", 1, nil, nil, reason), formation("new", 1, nil, nil, reason), good)
	check("a sync", 1)
	updated = updated.Add(time.Second)
	s.HandleFormationChange(formation("new", 2, nil, nil, reason))
	s.HandleFormationChange(formation("broken", 3, nil, nil, reason))
	check("a change", 3)

	// When the value is repaired, all goes on.
	sync(formation("broken", 3, env, []string{"redis"}, ""), formation("new", 1, env, []string{}, ""), good)
	if f := s.formations.Get("new", "r1"); f == nil || job.Formation != f {
		t.Errorf("after the repair: %+v", f)
	}
}

type sinkHost struct {
	utils.HostClient
	sinks map[string]string
}

func (h *sinkHost) ID() string { return "h1" }
func (h *sinkHost) AddSink(s *ct.Sink) error {
	if s.Config == nil {
		return fmt.Errorf("the sink %s has no config", s.ID)
	}
	h.sinks[s.ID] = string(*s.Config)
	return nil
}
func (h *sinkHost) RemoveSink(id string) error { delete(h.sinks, id); return nil }
func (h *sinkHost) GetSinks() (out []*ct.Sink, err error) {
	for id, config := range h.sinks {
		out = append(out, testSink(id, config))
	}
	return out, nil
}

func testSink(id, config string) *ct.Sink {
	sink := &ct.Sink{ID: id, Kind: ct.SinkKindSyslog}
	if config != "" {
		raw := json.RawMessage(config)
		sink.Config = &raw
	}
	return sink
}

// The logs of an app still go to a sink whose config cannot be read: it is no deleted one.
func TestASinkThatCannotBeRead(t *testing.T) {
	unreadable := func(id string) *ct.Sink {
		sink := testSink(id, "")
		sink.Unreadable = "cannot decrypt sinks.config of row " + id
		return sink
	}
	for _, async := range []bool{false, true} {
		s := newSyncTestScheduler()
		cc := &markingController{FakeControllerClient: testutils.NewFakeControllerClient()}
		s.ControllerClient = cc
		h := &sinkHost{sinks: map[string]string{"new": `"n"`, "gone": `"g"`}}
		s.hosts = map[string]*Host{"h1": {ID: "h1", Healthy: true, client: h}}
		sync := func(sinks ...*ct.Sink) {
			cc.sinks = sinks
			if !async {
				s.SyncSinks()
				return
			}
			s.applySinkList(sinks, nil)
			(<-s.loopApply)()
		}
		check := func(what string, want map[string]string) {
			t.Helper()
			if !maps.Equal(h.sinks, want) {
				t.Errorf("%s (async %v): the host has %v, want %v", what, async, h.sinks, want)
			}
		}
		// The scheduler starts, and the host has two sinks of before.
		sync(testSink("broken", `"b"`), testSink("good", `"1"`), unreadable("new"))
		check("at the start", map[string]string{"broken": `"b"`, "good": `"1"`, "new": `"n"`})
		sync(unreadable("broken"), testSink("good", `"2"`), unreadable("new"))
		check("a sync", map[string]string{"broken": `"b"`, "good": `"2"`, "new": `"n"`})
		s.HandleSinkChange(unreadable("broken"))
		s.HandleSinkChange(unreadable("new"))
		check("the stream", map[string]string{"broken": `"b"`, "good": `"2"`, "new": `"n"`})
		// A host that has an old config gets the last one that was read.
		h.sinks["broken"] = `"old"`
		sync(unreadable("broken"), testSink("good", `"2"`), unreadable("new"))
		check("a stale host", map[string]string{"broken": `"b"`, "good": `"2"`, "new": `"n"`})
		sync(testSink("good", `"2"`))
		check("both are deleted", map[string]string{"good": `"2"`})
	}
}
