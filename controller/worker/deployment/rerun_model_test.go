package deployment

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
	worker "github.com/randy-girard/flynn/controller/worker/types"
)

// modelCluster refuses a scale of a type that the release does not have, as the controller does.
// Each change of the app is a step, and one step can fail, or be the last one of the worker.
type modelCluster struct {
	*fakeFormationCluster
	store *fakeDeployStore
	dep   *ct.Deployment

	step, at int
	what     string // happens at step at: fail, stop or die
	written  bool   // the step has changed the app nevertheless
	died     chan struct{}
}

var errModel = errors.New("web job failed to start: exit 1")

func (m *modelCluster) do(change func() error) error {
	m.step++
	if m.step != m.at || m.what != "die" && m.store.rollingBack {
		return change()
	}
	if m.written {
		if err := change(); err != nil {
			return err
		}
	}
	switch m.what {
	case "fail":
		return errModel
	case "stop":
		return ct.ErrScalingStopped
	}
	close(m.died)
	select {} // the worker is gone
}

func (m *modelCluster) GetDeployment(string) (*ct.Deployment, error) {
	d := *m.dep
	d.Processes, d.Tags = copyFormation(&ct.Formation{Processes: d.Processes}).Processes, copyFormation(&ct.Formation{Tags: d.Tags}).Tags
	return m.store.view(d), nil
}

func (m *modelCluster) ScaleAppRelease(appID, releaseID string, opts ct.ScaleOptions) error {
	for typ := range opts.Processes {
		if _, ok := m.releases[releaseID].Processes[typ]; !ok {
			return ct.ValidationError{Message: "requested scale includes process types that do not exist in the release: " + typ}
		}
	}
	return m.do(func() error { return m.fakeFormationCluster.ScaleAppRelease(appID, releaseID, opts) })
}

func (m *modelCluster) SetAppRelease(appID, releaseID string) error {
	if m.what != "die" {
		m.written = false // an answer that is lost is asked for again
	}
	if m.what == "stop" {
		m.at = 0 // this step does not wait, so nothing stops it
	}
	return m.do(func() error { return m.fakeFormationCluster.SetAppRelease(appID, releaseID) })
}

func (m *modelCluster) DeleteFormation(appID, releaseID string) error {
	return m.fakeFormationCluster.DeleteFormation(appID, releaseID)
}

func (m *modelCluster) GetApp(id string) (*ct.App, error) { return &ct.App{ID: id}, nil }

func (m *modelCluster) ScheduleAppGarbageCollection(string) error { return nil }

// olderWorker runs dep as a controller from before the claims does, until step at. It writes
// nothing about its run.
func (m *modelCluster) olderWorker(what string, at int, written bool) error {
	m.step, m.at, m.what, m.written, m.died = 0, at, what, written, make(chan struct{})
	done := make(chan error, 1)
	go func(d ct.Deployment) {
		own := copyFormation(&ct.Formation{Processes: d.Processes, Tags: d.Tags})
		d.Processes, d.Tags = own.Processes, own.Tags
		_, err := performDeploy(m, &d)
		done <- err
	}(*m.dep)
	select {
	case err := <-done:
		if err == worker.ErrStopped {
			return nil
		}
		return err
	case <-m.died:
		return nil
	}
}

// olderWorkerLeaves says whether some step of an older worker leaves the counts now, and no
// process of the new release. Then nobody can tell whether the user scaled the app. The number of
// hosts is not part of the counts.
func (m *modelCluster) olderWorkerLeaves(now map[string]int) bool {
	return m.olderWorkerOnLeaves(now, "h1") || m.olderWorkerOnLeaves(now, m.hosts...)
}

func (m *modelCluster) olderWorkerOnLeaves(now map[string]int, hosts ...string) bool {
	for at := 1; ; at++ {
		f := newFakeFormationCluster(hosts...)
		f.releases, f.hostTags = m.releases, m.hostTags
		f.formations["old"] = copyFormation(&ct.Formation{AppID: "app", ReleaseID: "old", Processes: m.dep.Processes, Tags: m.dep.Tags})
		delete(f.formations["old"].Processes, "gone")
		other := &modelCluster{fakeFormationCluster: f, store: m.store, dep: m.dep}
		other.olderWorker("stop", at, true)
		if other.step < at || len(nonZero(f.formations["new"])) > 0 {
			return false
		}
		if reflect.DeepEqual(nonZero(f.formations["old"]), nonZero(&ct.Formation{Processes: now})) {
			return true
		}
	}
}

// modelDeployment runs one deployment to its end, perhaps with a worker that goes away, and says
// what is wrong afterwards. The scenario is what happened.
func modelDeployment(t *testing.T, seed int64) (scenario string, first bool, wrong string) {
	r := rand.New(rand.NewSource(seed))
	var said []string
	say := func(format string, args ...interface{}) { said = append(said, fmt.Sprintf(format, args...)) }
	strategy := []string{"all-at-once", "one-by-one", "one-down-one-up", "in-batches"}[r.Intn(4)]
	f := newFakeFormationCluster([]string{"h1", "h2", "h3"}[:1+2*r.Intn(2)]...)
	agent := ct.ProcessType{Omni: true, HostNetwork: r.Intn(2) == 0} // with the network of the host the old one stops first
	f.releases["old"] = &ct.Release{ID: "old", Processes: map[string]ct.ProcessType{"admin": {}, "agent": agent, "clock": {}, "web": {}, "worker": {}}}
	f.releases["new"] = &ct.Release{ID: "new", Processes: map[string]ct.ProcessType{"admin": {}, "agent": agent, "clock": {}, "web": {}, "cron": {}}}
	if r.Intn(2) == 0 {
		delete(f.releases["new"].Processes, "admin") // the first type that is moved
	}
	f.appRelease = "old"
	want := map[string]int{"admin": r.Intn(3), "agent": r.Intn(2), "clock": r.Intn(3), "web": r.Intn(4), "worker": r.Intn(3)}
	if want["admin"]+want["agent"]+want["clock"]+want["worker"] == 0 {
		want["web"]++ // the controller makes no job for an app without processes
	}
	batch := 1 + r.Intn(3)
	dep := &ct.Deployment{ID: "dep-1", AppID: "app", OldReleaseID: "old", NewReleaseID: "new", Strategy: strategy,
		DeployTimeout: 10, DeployBatchSize: &batch, Processes: map[string]int{}, Tags: map[string]map[string]string{"web": {"disk": "ssd"}}}
	for typ, n := range want {
		dep.Processes[typ] = n
	}
	f.hostTags = map[string]map[string]string{"h1": {"zone": "a"}, "h2": {"zone": "a"}, "h3": {"zone": "b"}}
	if r.Intn(2) == 0 {
		dep.Tags["agent"] = map[string]string{"zone": "a"}
	}
	agentTags := len(dep.Tags["agent"])
	if r.Intn(4) == 0 { // the deployment before this one took a type away, and this one was queued
		dep.Processes["gone"] = 1
	}
	say("%s of %d %v on %v, host network %v, the new release has %d types", strategy, batch, dep.Processes, f.hosts, agent.HostNetwork, len(f.releases["new"].Processes))
	made := time.Now().Add(-time.Hour)
	started, scaled := made.Add(time.Duration(r.Intn(2))*time.Minute), made.Add(-time.Minute)
	dep.CreatedAt = &made
	older := r.Intn(4) == 0
	if !older && r.Intn(2) == 0 {
		typ := []string{"admin", "agent", "clock", "web", "worker"}[r.Intn(5)]
		if want[typ] = r.Intn(6); typ == "agent" {
			want[typ] = r.Intn(2)
		}
		scaled = made.Add(time.Duration(1+r.Intn(3)) * 30 * time.Second)
	}
	store := &fakeDeployStore{ops: &[]string{}, startedAt: started}
	m := &modelCluster{fakeFormationCluster: f, store: store, dep: dep}
	if !scaled.Before(started) && m.olderWorkerLeaves(want) {
		scaled = started.Add(-time.Second)
	}
	if scaled.After(made) {
		say("scaled to %v (after the start %v)", want, !scaled.Before(started))
	}
	f.formations["old"] = copyFormation(&ct.Formation{AppID: "app", ReleaseID: "old", Processes: want, Tags: dep.Tags, UpdatedAt: &scaled})
	c := &context{client: m, logger: log15.New(), store: store}
	c.logger.SetHandler(log15.DiscardHandler())
	first = true
	if older {
		first = false
		err := m.olderWorker([]string{"die", "stop"}[r.Intn(2)], 1+r.Intn(12), r.Intn(4) > 0)
		if IsSkipRollback(err) {
			return strings.Join(said, ", "), first, "" // that ends the deployment
		}
		if err != nil {
			return strings.Join(said, ", "), first, "the older worker: " + err.Error()
		}
		say("an older worker is gone at %d (%s, written %v), old %v new %v", m.step, m.what, m.written, nonZero(f.formations["old"]), nonZero(f.formations["new"]))
		m2 := *m
		m = &m2
		c = &context{client: m, logger: c.logger, store: store}
	}
	for run := 0; run < 4; run++ {
		m.step, m.at, m.what, m.written, m.died = 0, 0, "", r.Intn(2) == 0, make(chan struct{})
		if n := r.Intn(4); n > 0 {
			m.what = []string{"fail", "stop", "die"}[n-1]
			m.at = 1 + r.Intn(12)
		}
		if run == 3 && m.what != "fail" {
			m.what, m.at = "", 0
		}
		done := make(chan error, 1)
		job := deployQueJob(t)
		go func() { done <- c.HandleDeployment(job) }()
		var err error
		select {
		case err = <-done:
		case <-m.died:
			err = errors.New("the worker is gone")
			m2 := *m // the one that is gone keeps the old one
			m = &m2
			c = &context{client: m, logger: c.logger, store: store}
			store.mu.Lock()
			store.claimedAt = time.Now().Add(-time.Hour)
			store.rollbackAt = time.Now().Add(-time.Hour)
			store.mu.Unlock()
		}
		if m.at > 0 && m.step >= m.at {
			say("%s at %d (written %v)", m.what, m.at, m.written)
		}
		if store.finishedAt != nil {
			break
		}
		if err == nil {
			return strings.Join(said, ", "), first, "que drops an unfinished deployment"
		}
		first = false
		// A lower count than that of the start is not told apart from a deployment that is half done.
		if !store.rollingBack && f.appRelease == "old" && r.Intn(3) == 0 {
			if typ, n := []string{"admin", "clock", "web", "worker"}[r.Intn(4)], r.Intn(7); n > want[typ] {
				want[typ] = n
				say("scale %s=%d (old %v new %v)", typ, n, nonZero(f.formations["old"]), nonZero(f.formations["new"]))
				f.formations["old"].Processes[typ] = n
			}
		}
		// The release is the current one already, and only the outcome was not written.
		if !store.rollingBack && f.appRelease == "new" && r.Intn(2) == 0 {
			typ, n := []string{"clock", "web"}[r.Intn(2)], r.Intn(7)
			want[typ] = n
			say("scale %s=%d on the new release (%v)", typ, n, nonZero(f.formations["new"]))
			if f.formations["new"] == nil { // every process was of a type that the new release lacks
				f.formations["new"] = &ct.Formation{AppID: "app", ReleaseID: "new", Processes: counts{}}
			}
			f.formations["new"].Processes[typ] = n
		}
	}
	scenario = strings.Join(said, ", ")
	var problems []string
	expect := func(what string, got, want interface{}) {
		if !reflect.DeepEqual(got, want) {
			problems = append(problems, fmt.Sprintf("%s: %v, want %v", what, got, want))
		}
	}
	if store.finishedAt == nil {
		return scenario, first, "it is not finished"
	}
	old, new := nonZero(f.formations["old"]), nonZero(f.formations["new"])
	pins := func(id string) (n int) {
		if form := f.formations[id]; form != nil {
			for _, tags := range form.Tags {
				if _, ok := tags[ct.FormationHostIDsTag]; ok {
					n++
				}
			}
		}
		return n
	}
	wantNew := counts{}
	for typ, n := range want {
		if _, ok := f.releases["new"].Processes[typ]; ok && n > 0 {
			wantNew[typ] = n
		}
	}
	if last := store.lastEvent(); last.Status == "failed" && !strings.Contains(last.Error, errModel.Error()) && !strings.Contains(last.Error, "stopped") {
		problems = append(problems, "it failed: "+last.Error)
	} else if last.Status == "complete" {
		expect("complete, new", new, wantNew)
		expect("complete, old", old, counts{})
		expect("complete, app release", f.appRelease, "new")
		expect("complete, pins", pins("new"), 0)
		if wantNew["agent"] > 0 {
			expect("complete, tags", len(f.formations["new"].Tags["agent"]), agentTags)
		}
	} else if strategy == "all-at-once" && reflect.DeepEqual(new, wantNew) {
		// The old release could not be stopped after the new one was up: that is not rolled back.
		expect("failed, app release", f.appRelease, "old")
	} else {
		expect("failed, old", old, nonZero(&ct.Formation{Processes: want}))
		expect("failed, new", new, counts{})
		expect("failed, app release", f.appRelease, "old")
		expect("failed, pins", pins("old"), 0)
		expect("failed, tags", f.formations["old"].Tags["web"], map[string]string{"disk": "ssd"})
		expect("failed, tags of the agent", len(f.formations["old"].Tags["agent"]), agentTags)
	}
	return scenario, first, strings.Join(problems, "; ")
}

// A deployment ends with what the app had when it started: on the new release, or on the old one
// when it failed. It does not matter which step fails or is the last one of a worker.
func TestDeploymentsEndWithTheCountsOfTheStart(t *testing.T) {
	shortTransientBudgets(t)
	defer func(w, c time.Duration) { omniStabilizeWindow, omniCoverWaitLimit = w, c }(omniStabilizeWindow, omniCoverWaitLimit)
	omniStabilizeWindow, omniCoverWaitLimit = 0, 100*time.Millisecond
	omniStopWaitLimit, omniStopPoll, apiRetryBudget = 100*time.Millisecond, time.Millisecond, 50*time.Millisecond
	const seeds = 1500
	bad := 0
	for seed := int64(1); seed <= seeds; seed++ {
		scenario, first, wrong := modelDeployment(t, seed)
		if wrong == "" {
			continue
		}
		if bad++; bad <= 12 {
			t.Errorf("seed %d, one run %v: %s\n  %s", seed, first, scenario, wrong)
		}
	}
	if bad > 0 {
		t.Errorf("%d of %d scenarios are wrong", bad, seeds)
	}
}
