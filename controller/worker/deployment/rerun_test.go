package deployment

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
)

// que can run a deployment again after all or part of it was done: the worker died, or the
// database did not answer at the end. The old release has fewer processes than it had, or none.

type counts map[string]int

// rerunFixture is an app that goes from old to new. The new release has no worker.
func rerunFixture(strategy string, original, old, new counts) (*context, *outcomeClient, *fakeDeployStore, *[]string) {
	c, client, store, ops := newOutcomeFixture(false)
	client.releases["old"].Processes = map[string]ct.ProcessType{"web": {}, "clock": {}, "worker": {}}
	client.releases["new"].Processes = map[string]ct.ProcessType{"web": {}, "clock": {}}
	client.dep.Strategy = strategy
	client.dep.Processes = original
	one := 1
	client.dep.DeployBatchSize = &one
	client.formations["old"].Processes = old
	if new != nil {
		client.formations["new"] = &ct.Formation{AppID: "app", ReleaseID: "new", Processes: new}
	}
	return c, client, store, ops
}

// nonZero is the running types of a release.
func nonZero(f *ct.Formation) counts {
	out := counts{}
	if f != nil {
		for typ, n := range f.Processes {
			if n != 0 {
				out[typ] = n
			}
		}
	}
	return out
}

func TestDeploymentThatRunsAgain(t *testing.T) {
	all := []string{"all-at-once", "one-by-one", "one-down-one-up", "in-batches"}
	for _, tc := range []struct {
		name               string
		original, old, new counts
		strategies         []string
		want               counts
	}{
		{"done, a type is gone", counts{"web": 2, "worker": 1}, counts{"web": 0, "worker": 0}, counts{"web": 2}, all, counts{"web": 2}},
		{"done, a type without processes is gone", counts{"web": 2, "worker": 0}, counts{"web": 0, "worker": 0}, counts{"web": 2}, all, counts{"web": 2}},
		{"new release up, old one not down", counts{"web": 2, "worker": 1}, counts{"web": 2, "worker": 1}, counts{"web": 2}, all, counts{"web": 2}},
		{"one type done", counts{"clock": 1, "web": 2}, counts{"clock": 0, "web": 2}, counts{"clock": 1}, all, counts{"clock": 1, "web": 2}},
		{"half done", counts{"web": 2}, counts{"web": 1}, counts{"web": 1}, []string{"one-by-one", "one-down-one-up", "in-batches"}, counts{"web": 2}},
		{"a failed deployment left something", counts{"web": 2, "clock": 0}, counts{"web": 2, "clock": 0}, counts{"clock": 1}, []string{"all-at-once"}, counts{"web": 2}},
		{"first run", counts{"web": 2, "clock": 1, "worker": 1}, counts{"web": 2, "clock": 1, "worker": 1}, nil, all, counts{"web": 2, "clock": 1}},

		{"done, then the new release was scaled up", counts{"web": 2, "worker": 1}, counts{"web": 0, "worker": 0}, counts{"web": 5}, all, counts{"web": 5}},
		{"done, then the new release was scaled down", counts{"web": 2}, counts{"web": 0}, counts{"web": 1}, []string{"all-at-once"}, counts{"web": 1}},
		// Until the end the old release is the release of the app, so flynn scale changes that one.
		{"done, then the app was scaled", counts{"web": 2, "clock": 1}, counts{"web": 5, "clock": 0}, counts{"web": 2, "clock": 1}, all, counts{"web": 5, "clock": 1}},
		{"scaled up before the first run", counts{"web": 2}, counts{"web": 5}, nil, all, counts{"web": 5}},
		{"scaled down before the first run", counts{"web": 2}, counts{"web": 1}, nil, []string{"all-at-once"}, counts{"web": 1}},
		{"scaled to 0 before the first run", counts{"web": 2}, counts{"web": 0}, nil, []string{"all-at-once"}, counts{}},
	} {
		for _, strategy := range tc.strategies {
			copyOf := func(c counts) counts {
				if c == nil {
					return nil
				}
				out := counts{}
				for k, v := range c {
					out[k] = v
				}
				return out
			}
			c, client, _, ops := rerunFixture(strategy, copyOf(tc.original), copyOf(tc.old), copyOf(tc.new))
			if err := c.HandleDeployment(deployQueJob(t)); err != nil {
				t.Errorf("%s, %s: %v", strategy, tc.name, err)
			}
			if got := nonZero(client.formations["new"]); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s, %s: the new release runs %v, want %v (ops %v)", strategy, tc.name, got, tc.want, *ops)
			}
			if got := nonZero(client.formations["old"]); len(got) != 0 {
				t.Errorf("%s, %s: the old release still runs %v", strategy, tc.name, got)
			}
			if indexOf(*ops, "finish:complete") < 0 {
				t.Errorf("%s, %s: ops %v", strategy, tc.name, *ops)
			}
			if tc.new == nil && indexOf(*ops, "scale:new") < 0 {
				t.Errorf("%s, %s: a first run did nothing: ops %v", strategy, tc.name, *ops)
			}
			if len(nonZero(&ct.Formation{Processes: tc.old})) == 0 && indexOf(*ops, "scale:new") >= 0 && tc.new != nil {
				t.Errorf("%s, %s: it scaled again although all is done: ops %v", strategy, tc.name, *ops)
			}
		}
	}
}

// The old release has fewer processes, or none, when the deployment runs again, and this run fails.
// The rollback starts what the app had before the deployment. Without an earlier run a lower count
// is the user's.
func TestRollbackOfADeploymentThatRunsAgain(t *testing.T) {
	shortTransientBudgets(t)
	original := counts{"web": 2, "worker": 1}
	for _, tc := range []struct {
		name, strategy string
		old, new, want counts
	}{
		{"done", "all-at-once", counts{"web": 0, "worker": 0}, counts{"web": 2}, original},
		{"done", "one-by-one", counts{"web": 0, "worker": 0}, counts{"web": 2}, original},
		{"half done", "one-by-one", counts{"web": 1, "worker": 1}, counts{"web": 1}, original},
		{"only types that are gone were stopped", "one-by-one", counts{"web": 2, "worker": 0}, nil, original},
		{"the old one stopped, no new one", "one-down-one-up", counts{"web": 1, "worker": 1}, nil, original},
		{"scaled up since", "one-by-one", counts{"web": 5, "worker": 0}, counts{"web": 2}, counts{"web": 5, "worker": 1}},
		{"first run, scaled down before", "all-at-once", counts{"web": 1, "worker": 0}, nil, counts{"web": 1}},
		{"first run, scaled down before", "one-by-one", counts{"web": 1, "worker": 1}, nil, counts{"web": 1, "worker": 1}},
		{"first run, the account was suspended", "one-by-one", counts{"web": 0, "worker": 0}, nil, counts{}},
	} {
		c, client, store, ops := rerunFixture(tc.strategy, counts{"web": 2, "worker": 1}, tc.old, tc.new)
		client.onSetRelease = func() error {
			return ct.ValidationError{Message: "refused"}
		}
		if !strings.HasPrefix(tc.name, "first run") {
			store.counts = &ct.Formation{Processes: original}
		}
		if tc.new != nil { // the pin of an omni roll
			client.dep.Tags = map[string]map[string]string{"web": {"disk": "ssd"}}
			store.counts.Tags = client.dep.Tags
			client.formations["old"].Tags = map[string]map[string]string{"web": {ct.FormationHostIDsTag: "h2"}}
		}
		if err := c.HandleDeployment(deployQueJob(t)); err != nil {
			t.Errorf("%s, %s: %v", tc.strategy, tc.name, err)
		}
		if got := nonZero(client.formations["old"]); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s, %s: after the rollback the old release runs %v, want %v (ops %v)", tc.strategy, tc.name, got, tc.want, *ops)
		}
		if tags := client.formations["old"].Tags["web"]; tc.new != nil && !reflect.DeepEqual(tags, client.dep.Tags["web"]) {
			t.Errorf("%s, %s: after the rollback the old release has the tags %v", tc.strategy, tc.name, tags)
		}
		if store.lastEvent().Status != "failed" {
			t.Errorf("%s, %s: %+v", tc.strategy, tc.name, store.lastEvent())
		}
	}

	// It is not known what an earlier run did: nothing is stopped.
	c, client, _, ops := rerunFixture("all-at-once", original, counts{"web": 0, "worker": 0}, counts{"web": 2})
	client.callErr = func(call, releaseID string) error {
		if call == "get_formation" && releaseID == "new" {
			return errors.New("connection refused")
		}
		return nil
	}
	if err := c.HandleDeployment(deployQueJob(t)); err != nil {
		t.Error(err)
	}
	if got := nonZero(client.formations["new"]); !reflect.DeepEqual(got, counts{"web": 2}) {
		t.Errorf("the new release runs %v (ops %v)", got, *ops)
	}
}

// The controller refuses the whole scale when the release does not have one of the types. A
// deployment that was queued counts a type that the one before it took away.
func TestRollbackWithoutATypeThatTheOldReleaseDoesNotHave(t *testing.T) {
	shortTransientBudgets(t)
	for _, tc := range []struct {
		name, strategy string
		old, new       counts
		resumed        bool
	}{
		{name: "first run", strategy: "one-down-one-up", old: counts{"web": 2}},
		{name: "again", strategy: "one-by-one", old: counts{"web": 1}, new: counts{"web": 1}},
		{name: "again", strategy: "all-at-once", old: counts{"web": 0}, new: counts{"web": 2}},
		{name: "the rollback is resumed", strategy: "one-by-one", old: counts{"web": 0}, new: counts{"web": 2}, resumed: true},
	} {
		c, client, store, _ := rerunFixture(tc.strategy, counts{"web": 2, "gone": 1}, tc.old, tc.new)
		m := &modelCluster{fakeFormationCluster: client.fakeFormationCluster, store: store, dep: &client.dep, what: "fail", at: 1, written: true}
		c.client = m
		if tc.new != nil {
			store.counts = &ct.Formation{Processes: client.dep.Processes}
			m.putErr = map[string]error{}
		}
		if tc.new != nil && nonZero(m.formations["old"])["web"] == 0 {
			m.callErr = func(call, _ string) error { // all is done, and the last step is refused
				if call == "set_release" {
					return errModel
				}
				return nil
			}
			m.at = 0
		}
		store.rollingBack, store.rollbackAt = tc.resumed, time.Now().Add(-time.Hour)
		if err := c.HandleDeployment(deployQueJob(t)); err != nil {
			t.Errorf("%s, %s: %v", tc.strategy, tc.name, err)
		}
		if got := nonZero(m.formations["old"]); !reflect.DeepEqual(got, counts{"web": 2}) || m.formations["new"] != nil {
			t.Errorf("%s, %s: after the rollback the old release runs %v, and the new one %v", tc.strategy, tc.name, got, nonZero(m.formations["new"]))
		}
	}
}

// The user scaled the app after the deployment was made and before it ran. That count is written
// down before anything moves, so it survives a rollback and another run.
func TestDeploymentTakesTheCountsOfItsStart(t *testing.T) {
	shortTransientBudgets(t)
	for _, strategy := range []string{"all-at-once", "one-by-one", "one-down-one-up", "in-batches"} {
		// It fails: a type at 0 is not started again.
		c, client, store, _ := rerunFixture(strategy, counts{"web": 2, "worker": 1}, counts{"web": 1, "worker": 0}, nil)
		client.onSetRelease = func() error { return ct.ValidationError{Message: "refused"} }
		if err := c.HandleDeployment(deployQueJob(t)); err != nil {
			t.Errorf("%s: %v", strategy, err)
		}
		if got := nonZero(client.formations["old"]); !reflect.DeepEqual(got, counts{"web": 1}) {
			t.Errorf("%s: after the rollback the old release runs %v", strategy, got)
		}

		// The worker goes away near the end, with 5 new processes up and an old one left.
		c, client, store, ops := rerunFixture(strategy, counts{"web": 1}, counts{"web": 5}, nil)
		store.counts = &ct.Formation{Processes: map[string]int{"web": 5}} // what the first run wrote
		client.formations["old"].Processes, client.formations["new"] = counts{"web": 1}, &ct.Formation{AppID: "app", ReleaseID: "new", Processes: counts{"web": 5}}
		if strategy == "all-at-once" {
			client.formations["old"].Processes = counts{"web": 5}
		}
		if err := c.HandleDeployment(deployQueJob(t)); err != nil {
			t.Errorf("%s: %v", strategy, err)
		}
		if got := nonZero(client.formations["new"]); !reflect.DeepEqual(got, counts{"web": 5}) {
			t.Errorf("%s: the new release runs %v (ops %v)", strategy, got, *ops)
		}

		// Nothing moves before the counts are written.
		c, client, store, ops = rerunFixture(strategy, counts{"web": 1}, counts{"web": 5}, nil)
		store.countsErr = errors.New("connection refused")
		if err := c.HandleDeployment(deployQueJob(t)); !errors.Is(err, errNoClaimAnswer) || len(*ops) != 0 {
			t.Errorf("%s: %v, ops %v", strategy, err, *ops)
		}
		store.countsErr = nil
		job := deployQueJob(t)
		job.ErrorCount = 1
		if err := c.HandleDeployment(job); err != nil || store.counts == nil || store.counts.Processes["web"] != 5 {
			t.Errorf("%s: %v, counts %v", strategy, err, store.counts)
		}

		// A try that moved nothing is no earlier run: the type that the user stopped stays at 0.
		c, client, store, _ = rerunFixture(strategy, counts{"web": 2, "worker": 1}, counts{"web": 2, "worker": 0}, nil)
		store.countsErr = errors.New("connection refused")
		c.HandleDeployment(deployQueJob(t))
		store.countsErr = nil
		client.onSetRelease = func() error { return ct.ValidationError{Message: "refused"} }
		if err := c.HandleDeployment(job); err != nil {
			t.Errorf("%s: %v", strategy, err)
		}
		if got := nonZero(client.formations["old"]); !reflect.DeepEqual(got, counts{"web": 2}) {
			t.Errorf("%s: after the rollback the old release runs %v", strategy, got)
		}
	}
}

// A failed deployment whose processes could not be removed is no earlier run of this one.
func TestProcessesFromBeforeTheDeployment(t *testing.T) {
	shortTransientBudgets(t)
	made := time.Now()
	for _, tc := range []struct {
		changed time.Time
		want    counts
	}{
		{made.Add(-time.Minute), counts{"web": 1}},             // the count of the user
		{made.Add(time.Second), counts{"web": 2, "worker": 1}}, // an older controller moved them
	} {
		c, client, store, _ := rerunFixture("one-by-one", counts{"web": 2, "worker": 1}, counts{"web": 1, "worker": 0}, counts{"web": 1})
		store.startedAt, client.formations["new"].UpdatedAt = made, &tc.changed
		client.onSetRelease = func() error { return ct.ValidationError{Message: "refused"} }
		if err := c.HandleDeployment(deployQueJob(t)); err != nil {
			t.Error(err)
		}
		if got := nonZero(client.formations["old"]); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("after the rollback the old release runs %v, want %v", got, tc.want)
		}
	}

	// The user scaled the app to 0. The new release has a formation nevertheless: the next
	// deployment reads it.
	for _, left := range []counts{nil, {"web": 1}} {
		c, client, store, ops := rerunFixture("one-by-one", counts{"web": 2}, counts{"web": 0}, left)
		if before := made.Add(-time.Minute); left != nil {
			store.startedAt, client.formations["new"].UpdatedAt = made, &before
		}
		if err := c.HandleDeployment(deployQueJob(t)); err != nil {
			t.Error(err)
		}
		if form := client.formations["new"]; form == nil || len(nonZero(form)) != 0 || indexOf(*ops, "finish:complete") < 0 {
			t.Errorf("before %v: the new release has %+v (ops %v)", left, form, *ops)
		}
	}

	// Another worker took the deployment before the counts were written.
	c, _, store, ops := rerunFixture("one-by-one", counts{"web": 2}, counts{"web": 1}, nil)
	store.onCounts = func() { store.claimedBy = "other" }
	if err := c.HandleDeployment(deployQueJob(t)); err != errDeploymentClaimed || len(*ops) != 0 {
		t.Errorf("got %v, ops %v", err, *ops)
	}
}

// The worker of an older controller stops the first process of a one-down-one-up and is gone before
// the new one starts. It leaves no claim, no counts and no new process. A user who scaled the app
// before the deployment started, or to anything else, is not taken for it.
func TestTheCountThatAnOlderWorkerLeft(t *testing.T) {
	shortTransientBudgets(t)
	start := time.Now()
	before, after := start.Add(-time.Second), start.Add(time.Second)
	pin := map[string]map[string]string{"web": {ct.FormationHostIDsTag: "h2"}}
	for _, tc := range []struct {
		name          string
		strategy      string
		original, old counts
		tags          map[string]map[string]string
		changed       time.Time
		want          counts
	}{
		{"it stopped the only one", "one-down-one-up", counts{"web": 1}, counts{"web": 0}, nil, after, counts{"web": 1}},
		{"it stopped the first of two types", "one-down-one-up", counts{"clock": 2, "web": 3}, counts{"clock": 1, "web": 3}, nil, after, counts{"clock": 2, "web": 3}},
		{"it pinned an omni type", "one-by-one", counts{"web": 1}, counts{"web": 1}, pin, after, counts{"web": 1}},
		{"nothing, the user changed the tags", "one-by-one", counts{"web": 1}, counts{"web": 1}, map[string]map[string]string{"web": {"disk": "ssd"}}, after, counts{"web": 1}},
		{"scaled before the start", "one-down-one-up", counts{"web": 2}, counts{"web": 1}, nil, before, counts{"web": 1}},
		{"scaled the second type", "one-down-one-up", counts{"clock": 2, "web": 3}, counts{"clock": 2, "web": 2}, nil, after, counts{"clock": 2, "web": 2}},
		{"scaled by two", "one-down-one-up", counts{"web": 3}, counts{"web": 1}, nil, after, counts{"web": 1}},
		{"another strategy", "one-by-one", counts{"web": 2}, counts{"web": 1}, nil, after, counts{"web": 1}},
		// The new release does not have these, so stopping them starts nothing.
		{"it stopped a type that goes away, and the next", "one-down-one-up", counts{"admin": 1, "web": 1}, counts{"admin": 0, "web": 0}, nil, after, counts{"admin": 1, "web": 1}},
		{"it stopped types that go away", "one-by-one", counts{"admin": 2, "agent": 3, "web": 1}, counts{"admin": 0, "agent": 1, "web": 1}, nil, after, counts{"admin": 2, "agent": 3, "web": 1}},
		{"it stopped a batch of a type that goes away", "in-batches", counts{"admin": 3, "web": 1}, counts{"admin": 1, "web": 1}, nil, after, counts{"admin": 3, "web": 1}},
		{"nothing but types that go away", "all-at-once", counts{"admin": 2, "agent": 1}, counts{"admin": 0, "agent": 0}, nil, after, counts{"admin": 2, "agent": 1}},
		{"scaled the second that goes away", "one-by-one", counts{"admin": 1, "agent": 3, "web": 1}, counts{"admin": 1, "agent": 1, "web": 1}, nil, after, counts{"admin": 1, "agent": 1, "web": 1}},
		{"scaled two that go away", "one-by-one", counts{"admin": 3, "agent": 2, "web": 1}, counts{"admin": 1, "agent": 1, "web": 1}, nil, after, counts{"admin": 1, "agent": 1, "web": 1}},
		{"scaled one down and one up", "one-by-one", counts{"admin": 2, "agent": 1, "web": 1}, counts{"admin": 0, "agent": 3, "web": 1}, nil, after, counts{"agent": 3, "web": 1}},
		{"scaled to 0", "all-at-once", counts{"web": 2}, counts{"web": 0}, nil, after, counts{}},
		{"scaled to 1", "all-at-once", counts{"admin": 2}, counts{"admin": 1}, nil, after, counts{"admin": 1}},
		{"scaled one that goes away", "all-at-once", counts{"admin": 2, "web": 1}, counts{"admin": 0, "web": 1}, nil, after, counts{"web": 1}},
	} {
		for _, fails := range []bool{false, true} {
			c, client, store, ops := rerunFixture(tc.strategy, tc.original, counts{}, nil)
			client.releases["old"].Processes["admin"], client.releases["old"].Processes["agent"] = ct.ProcessType{}, ct.ProcessType{}
			client.formations["old"] = copyFormation(&ct.Formation{AppID: "app", ReleaseID: "old", Processes: tc.old, Tags: tc.tags, UpdatedAt: &tc.changed})
			store.startedAt = start
			release := "new"
			if fails {
				release = "old"
				client.onSetRelease = func() error { return ct.ValidationError{Message: "refused"} }
			}
			if err := c.HandleDeployment(deployQueJob(t)); err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			form, want := client.formations[release], counts{}
			for typ, n := range tc.want {
				if _, kept := client.releases["new"].Processes[typ]; fails || kept {
					want[typ] = n
				}
			}
			if got := nonZero(form); !reflect.DeepEqual(got, want) || form != nil && form.Tags["web"][ct.FormationHostIDsTag] != "" || form != nil && form.Tags["web"]["disk"] != tc.tags["web"]["disk"] {
				t.Errorf("%s, fails %v: the app runs %v, want %v (ops %v)", tc.name, fails, got, want, *ops)
			}
		}
	}
}

// A run stops all jobs of an omni type on its only host.
func TestTheOmniCountThatAnOlderWorkerLeft(t *testing.T) {
	d := &ct.Deployment{Strategy: "one-by-one", Processes: counts{"web": 3}}
	release := &ct.Release{Processes: map[string]ct.ProcessType{"web": {Omni: true, HostNetwork: true}}}
	for n, want := range []bool{true, false, false} {
		if got := stoppedInOrder([]string{"web"}, d, &ct.Formation{Processes: counts{"web": n}}, release); got != want {
			t.Errorf("%d of 3: a run left it: %v", n, got)
		}
	}
}

// Only the outcome was not written: the new release is current. The user has scaled it since.
func TestDeploymentThatIsCurrentRunsAgain(t *testing.T) {
	for _, strategy := range []string{"all-at-once", "one-by-one", "one-down-one-up", "in-batches"} {
		c, client, store, ops := rerunFixture(strategy, counts{"web": 0, "clock": 2}, counts{"web": 0, "clock": 0}, counts{"web": 3, "clock": 0})
		store.counts = &ct.Formation{Processes: client.dep.Processes}
		client.appRelease = "new"
		if err := c.HandleDeployment(deployQueJob(t)); err != nil {
			t.Errorf("%s: %v", strategy, err)
		}
		if got := nonZero(client.formations["new"]); !reflect.DeepEqual(got, counts{"web": 3}) || indexOf(*ops, "finish:complete") < 0 {
			t.Errorf("%s: the new release runs %v (ops %v)", strategy, got, *ops)
		}
	}

	// It is current because someone set it, and not all processes have moved yet.
	for _, moved := range []int{0, 1} {
		c, client, store, ops := rerunFixture("one-by-one", counts{"web": 2}, counts{"web": 2 - moved}, counts{"web": moved})
		store.counts = &ct.Formation{Processes: client.dep.Processes}
		client.appRelease = "new"
		if err := c.HandleDeployment(deployQueJob(t)); err != nil {
			t.Error(err)
		}
		if got := nonZero(client.formations["new"]); !reflect.DeepEqual(got, counts{"web": 2}) {
			t.Errorf("%d moved: the new release runs %v (ops %v)", moved, got, *ops)
		}
	}
}

// The databases and discoverd are rolled by their own rules, with the counts of the deployment.
func TestStrategiesThatDoNotTakeTheCounts(t *testing.T) {
	for _, strategy := range []string{"sirenia", "discoverd-meta", "one-by-one"} {
		store := &fakeDeployStore{ops: &[]string{}, claimedBy: "w"}
		c := &context{logger: log15.New(), store: store}
		tags := map[string]map[string]string{"web": {"disk": "ssd"}}
		d := &ct.Deployment{Strategy: strategy, Processes: counts{"web": 3, "worker": 1}, Tags: tags}
		if err := c.takeCounts(c.logger, d, &ct.Formation{Processes: counts{"web": 5, "worker": 0}}, false, true, "w"); err != nil {
			t.Fatal(err)
		}
		want, wantTags := map[string]int{"web": 3, "worker": 1}, 1
		if strategy == "one-by-one" {
			want, wantTags = map[string]int{"web": 5, "worker": 0}, 0
		}
		if store.counts == nil { // that a run began is written for all of them
			t.Fatalf("%s: nothing is written", strategy)
		}
		if !reflect.DeepEqual(d.Processes, want) || !reflect.DeepEqual(store.counts.Processes, want) || len(d.Tags) != wantTags || len(store.counts.Tags) != wantTags {
			t.Errorf("%s: the deployment has %v %v, written is %+v", strategy, d.Processes, d.Tags, store.counts)
		}
	}
}

// Their own rules say what is left to do when the new release is current already.
func TestStrategiesThatAlwaysRunAgain(t *testing.T) {
	for _, strategy := range []string{"sirenia", "discoverd-meta"} {
		c, client, store, ops := rerunFixture(strategy, counts{"web": 1}, counts{"web": 0}, counts{"web": 1})
		store.counts = &ct.Formation{Processes: client.dep.Processes}
		client.appRelease = "new"
		if err := c.HandleDeployment(deployQueJob(t)); err != nil {
			t.Errorf("%s: %v", strategy, err)
		}
		if client.performs == 0 {
			t.Errorf("%s: the deployment did not run (ops %v)", strategy, *ops)
		}
	}
}

// The roll pins an omni type to hosts. It keeps the tags of the user, also in between: they say on
// which hosts the type can run.
func TestOmniRollKeepsTheTagsOfTheUser(t *testing.T) {
	shortTransientBudgets(t)
	for _, strategy := range []string{"one-by-one", "one-down-one-up"} {
		for _, hostNetwork := range []bool{false, true} {
			for _, fails := range []bool{false, true} {
				c, client, store, ops := rerunFixture(strategy, counts{"web": 1}, counts{"web": 1}, nil)
				client.hosts = []string{"h1", "h2", "h3"}
				client.hostTags = map[string]map[string]string{"h1": {"zone": "a"}, "h2": {"zone": "a"}, "h3": {"zone": "b"}}
				for _, id := range []string{"old", "new"} {
					client.releases[id].Processes["web"] = ct.ProcessType{Omni: true, HostNetwork: hostNetwork}
				}
				client.formations["old"].Tags = map[string]map[string]string{"web": {"zone": "a"}}
				store.startedAt = time.Now()
				client.formations["old"].UpdatedAt = new(time.Time)
				pins := 0
				client.observe = func(f *fakeFormationCluster) {
					for id, form := range f.formations {
						if tags := form.Tags["web"]; tags["zone"] != "a" {
							t.Errorf("%s, host network %v: %s has the tags %v (ops %v)", strategy, hostNetwork, id, tags, *ops)
						} else if tags[ct.FormationHostIDsTag] != "" {
							pins++
						}
					}
				}
				release := "new"
				if fails {
					release = "old"
					client.onSetRelease = func() error { return ct.ValidationError{Message: "refused"} }
				}
				if err := c.HandleDeployment(deployQueJob(t)); err != nil {
					t.Errorf("%s: %v", strategy, err)
				}
				form := client.formations[release]
				if want := map[string]string{"zone": "a"}; !reflect.DeepEqual(form.Tags["web"], want) || form.Processes["web"] != 1 || pins == 0 {
					t.Errorf("%s, host network %v, fails %v: the app has %v %v after %d pins, want %v", strategy, hostNetwork, fails, form.Processes, form.Tags, pins, want)
				}
				if n := strings.Count(strings.Join(*ops, " "), "scale:new"); n != 2 { // a pin to h1, and none
					t.Errorf("%s, host network %v: the new release was scaled %d times (ops %v)", strategy, hostNetwork, n, *ops)
				}
			}
		}
	}
}

// There is no job to wait for when the app has an omni type at 0.
func TestRollWithAnOmniTypeAtZero(t *testing.T) {
	shortTransientBudgets(t)
	for _, strategy := range []string{"one-by-one", "one-down-one-up", "in-batches", "all-at-once"} {
		c, client, store, ops := rerunFixture(strategy, counts{"clock": 0, "web": 2}, counts{"clock": 0, "web": 2}, nil)
		for _, id := range []string{"old", "new"} {
			client.releases[id].Processes["clock"] = ct.ProcessType{Omni: true}
		}
		// The new release has no worker, and a pin was left. The tags of the user stay.
		client.releases["old"].Processes["worker"] = ct.ProcessType{Omni: true}
		client.formations["old"].Processes["worker"] = 0
		client.formations["old"].Tags = map[string]map[string]string{"worker": {ct.FormationHostIDsTag: "h2"}, "clock": {"disk": "ssd"}}
		store.startedAt = time.Now()
		client.formations["old"].UpdatedAt = new(time.Time)
		if err := c.HandleDeployment(deployQueJob(t)); err != nil {
			t.Errorf("%s: %v", strategy, err)
		}
		if got := nonZero(client.formations["new"]); !reflect.DeepEqual(got, counts{"web": 2}) || indexOf(*ops, "finish:complete") < 0 {
			t.Errorf("%s: the new release runs %v (ops %v)", strategy, got, *ops)
		}
		form := client.formations["new"]
		if _, ok := form.Processes["worker"]; ok || form.Tags["clock"]["disk"] != "ssd" {
			t.Errorf("%s: the new release has %+v", strategy, form)
		}
	}
}

// The last step of an omni roll takes the pins to the hosts away. A run that ended before that
// is not done: the last host has no job.
func TestOmniDeploymentThatRunsAgainFinishesTheRoll(t *testing.T) {
	shortTransientBudgets(t)
	for _, gone := range []bool{false, true} {
		f := newControllerRoll()
		dep := controllerDeployment("old", "new")
		if gone {
			dep.Processes["cron"] = 1
		}
		f.formations["old"].Processes = map[string]int{"scheduler": 0, "web": 0, "worker": 0}
		f.formations["new"] = &ct.Formation{AppID: "controller", ReleaseID: "new", Processes: map[string]int{},
			Tags: map[string]map[string]string{"scheduler": {ct.FormationHostIDsTag: "devnode1,devnode2"}}}
		for typ, n := range dep.Processes {
			if typ != "cron" {
				f.formations["new"].Processes[typ] = n
			}
		}
		runSuccessfulDeploy(t, f, dep)
		if tags := f.formations["new"].Tags["scheduler"]; tags[ct.FormationHostIDsTag] != "" {
			t.Errorf("a type is gone %v: the scheduler is still pinned: %v", gone, tags)
		}
	}
}

// The roll of the engines waits for as many as it replaces, so it does not take over a higher count.
func TestScaledUpEnginesAreNotAdopted(t *testing.T) {
	d := &DeployJob{
		Deployment:   &ct.Deployment{Strategy: "sirenia", Processes: counts{"postgres": 3, "web": 2}},
		logger:       log15.New(),
		newRelease:   &ct.Release{Env: map[string]string{"SIRENIA_PROCESS": "postgres"}},
		oldFormation: &ct.Formation{Processes: counts{"postgres": 5, "web": 4}},
	}
	d.adoptScale(d.logger)
	if !reflect.DeepEqual(d.Processes, map[string]int{"postgres": 3, "web": 4}) {
		t.Errorf("got %v", d.Processes)
	}
}

// The databases: a deployment that is done does not move the engines again.
func TestSireniaDeploymentThatRunsAgain(t *testing.T) {
	for what, tc := range map[string]struct{ original, new counts }{
		"done":                 {counts{"postgres": 3, "web": 2}, counts{"postgres": 3, "web": 2}},
		"done, a type is gone": {counts{"postgres": 3, "web": 2, "worker": 1}, counts{"postgres": 3, "web": 2}},
		"done, then scaled up": {counts{"postgres": 3, "web": 2}, counts{"postgres": 3, "web": 4}},
	} {
		f := newFakeFormationCluster("devnode1", "devnode2", "devnode3")
		postgresReleases(f, relCurrent, relNew)
		f.releases[relCurrent].Processes["worker"] = ct.ProcessType{}
		f.formations[relCurrent] = &ct.Formation{AppID: "postgres", ReleaseID: relCurrent, Processes: map[string]int{"postgres": 0, "web": 0, "worker": 0}}
		f.formations[relNew] = &ct.Formation{AppID: "postgres", ReleaseID: relNew, Processes: map[string]int{}}
		for typ, n := range tc.new {
			f.formations[relNew].Processes[typ] = n
		}
		f.appRelease = relCurrent
		s := &fakeSireniaCluster{members: []string{relNew, relNew, relNew}}
		s.install(t, f)
		roll := sireniaRollHA
		sireniaRollHA = func(d *DeployJob, processType string, proc ct.ProcessType, stopped *[]string, l log15.Logger) error {
			t.Errorf("%s: the engines are moved again", what)
			return errors.Join(roll(d, processType, proc, stopped, l))
		}
		low := watchCapacity(f)
		runSuccessfulDeploy(t, f, postgresDeploy(tc.original))
		assertEnginesOn(t, f, s, relNew, low)
		if got := nonZero(f.formations[relNew]); !reflect.DeepEqual(got, tc.new) {
			t.Errorf("%s: the new release runs %v, want %v", what, got, tc.new)
		}
	}
}
