package main

import (
	"fmt"
	"maps"
	"testing"

	"github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
)

// oldHost is a flynn-host from before a kind of sink: it refuses to add one.
type oldHost struct {
	sinkHost
	refuses ct.SinkKind
	asked   int
}

func (h *oldHost) AddSink(s *ct.Sink) error {
	h.asked++
	if s.Kind == h.refuses {
		return fmt.Errorf("unknown sink kind: %q", s.Kind)
	}
	return h.sinkHost.AddSink(s)
}

// CORE-90: a host that joined, was updated or was away for a moment gets the sinks that it
// lacks with the next sync. Before, only a change of the sink or a new scheduler gave it one.
func TestAHostGetsTheSinksThatItLacks(t *testing.T) {
	for _, async := range []bool{false, true} {
		s := newSyncTestScheduler()
		cc := &markingController{FakeControllerClient: testutils.NewFakeControllerClient()}
		s.ControllerClient = cc
		cc.sinks = []*ct.Sink{testSink("one", `"1"`), testSink("two", `"2"`)}
		cc.sinks[1].Kind = "app_syslog"
		// Nobody knows the config of this one, so no host can get it.
		cc.sinks = append(cc.sinks, &ct.Sink{ID: "three", Unreadable: "cannot decrypt sinks.config"})
		sync := func() {
			if !async {
				s.SyncSinks()
				return
			}
			s.applySinkList(cc.sinks, nil)
			(<-s.loopApply)()
		}
		h := &oldHost{sinkHost: sinkHost{sinks: map[string]string{}}, refuses: "app_syslog"}
		s.hosts = map[string]*Host{"h1": {ID: "h1", Healthy: true, client: h}}
		check := func(what string, want map[string]string, asked int) {
			t.Helper()
			if !maps.Equal(h.sinks, want) || h.asked != asked {
				t.Errorf("%s (async %v): the host has %v after %d requests, want %v after %d", what, async, h.sinks, h.asked, want, asked)
			}
			h.asked = 0
		}
		one, both := map[string]string{"one": `"1"`}, map[string]string{"one": `"1"`, "two": `"2"`}
		sync()
		check("an old host", one, 2)
		sync()
		check("it is asked again", one, 1)
		h.refuses = ""
		sync()
		check("the host is updated", both, 1)
		sync()
		check("nothing to do", both, 0)
		h.sinks = map[string]string{}
		sync()
		check("a new host", both, 2)
	}
}

// A sync that runs while a sink is deleted can give it back to a host. The next one follows at
// once and takes it away.
func TestADeletedSinkIsNotGivenBack(t *testing.T) {
	s := newSyncTestScheduler()
	s.hosts = nil
	s.sinks = map[string]*ct.Sink{"one": testSink("one", `"1"`)}
	s.HandleSinkChange(testSink("one", ""))
	if s.sinksAgain {
		t.Error("a sync follows, but none was running")
	}
	s.sinks = map[string]*ct.Sink{"one": testSink("one", `"1"`)}
	s.sinksInFlight = true
	s.HandleSinkChange(testSink("one", ""))
	if !s.sinksAgain {
		t.Error("no sync follows the one that was running")
	}
}
