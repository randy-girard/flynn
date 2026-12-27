package main

import (
	"reflect"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// CORE-35-F2: attaching or detaching a database over the API changes no formation, so the
// scheduler kept the list it got first, and a job that it started later could resolve a
// database that was detached. Each formation sync reads the list again.
func TestJobsStartedAfterADetachDoNotResolveTheDatabase(t *testing.T) {
	s := newSyncTestScheduler()
	updated := time.Now()
	formation := func(processes map[string]int, allow, engines []string) *ct.ExpandedFormation {
		return &ct.ExpandedFormation{
			App:            &ct.App{ID: "shop", Name: "shop"},
			Release:        &ct.Release{ID: "r1", Processes: map[string]ct.ProcessType{"web": {}}},
			Processes:      processes,
			UpdatedAt:      updated,
			DiscoverdAllow: allow, DiscoverdEngines: engines,
		}
	}
	sync := func(ef *ct.ExpandedFormation) map[string]string {
		s.applyFormationFetch(formationFetch{seq: s.formationSeq, formations: []*ct.ExpandedFormation{ef}}, 0)
		f := s.formations.Get("shop", "r1")
		if got := map[string]int(f.GetProcesses()); !reflect.DeepEqual(got, ef.Processes) {
			t.Fatalf("processes = %v, want %v", got, ef.Processes)
		}
		return utils.JobConfig(f.ExpandedFormation, "web", "h1", "").Metadata
	}
	web := map[string]int{"web": 1}
	for _, tc := range []struct {
		what           string
		allow, engines []string
		wantAllow      string
		wantEngines    string
	}{
		{"at first", []string{"redis-a"}, []string{"other-a"}, "redis-a", "other-a"},
		{"attached", []string{"redis-a", "redis-b"}, []string{"other-a"}, "redis-a,redis-b", "other-a"},
		{"detached", []string{}, nil, "", ""},
	} {
		meta := sync(formation(web, tc.allow, tc.engines))
		allow, stamped := meta[netpolicy.MetaJobDiscoverdAllow]
		if !stamped || allow != tc.wantAllow || meta[netpolicy.MetaJobDiscoverdEngines] != tc.wantEngines {
			t.Errorf("%s: got %v", tc.what, meta)
		}
	}

	// A controller from before the list sends none, during an update. A list from an older
	// state of the formation is not newer than the one that is there.
	if meta := sync(formation(web, []string{"redis-c"}, nil)); meta[netpolicy.MetaJobDiscoverdAllow] != "redis-c" {
		t.Errorf("got %v", meta)
	}
	stale := formation(web, []string{"redis-a"}, nil)
	stale.UpdatedAt = updated.Add(-time.Second)
	for what, ef := range map[string]*ct.ExpandedFormation{"none": formation(web, nil, nil), "stale": stale} {
		if meta := sync(ef); meta[netpolicy.MetaJobDiscoverdAllow] != "redis-c" {
			t.Errorf("%s: got %v", what, meta)
		}
	}
}
