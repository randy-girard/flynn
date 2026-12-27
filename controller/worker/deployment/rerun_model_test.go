package deployment

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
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

// firstMoved says whether now is original with one process less of the first type.
func firstMoved(now, original map[string]int) bool {
	types := make([]string, 0, len(now))
	for typ := range now {
		types = append(types, typ)
	}
	sort.Strings(types)
	missing := 1
	for _, typ := range types {
		if now[typ] != original[typ]-missing && original[typ] > 0 || original[typ] == 0 && now[typ] != 0 {
			return false
		}
		if original[typ] > 0 {
			missing = 0
		}
	}
	return missing == 0
}

// modelDeployment runs one deployment to its end, perhaps with a worker that goes away, and says
// what is wrong afterwards. The scenario is what happened.
func modelDeployment(t *testing.T, seed int64) (scenario string, first bool, wrong string) {
	r := rand.New(rand.NewSource(seed))
	var said []string
	say := func(format string, args ...interface{}) { said = append(said, fmt.Sprintf(format, args...)) }
	strategy := []string{"all-at-once", "one-by-one", "one-down-one-up", "in-batches"}[r.Intn(4)]
	f := newFakeFormationCluster("h1", "h2", "h3")
	f.releases["old"] = &ct.Release{ID: "old", Processes: map[string]ct.ProcessType{"agent": {Omni: true}, "clock": {}, "web": {}, "worker": {}}}
	f.releases["new"] = &ct.Release{ID: "new", Processes: map[string]ct.ProcessType{"agent": {Omni: true}, "clock": {}, "web": {}, "cron": {}}}
	f.appRelease = "old"
	want := map[string]int{"agent": r.Intn(2), "clock": r.Intn(3), "web": 1 + r.Intn(4), "worker": r.Intn(3)}
	batch := 1 + r.Intn(3)
	dep := &ct.Deployment{ID: "dep-1", AppID: "app", OldReleaseID: "old", NewReleaseID: "new", Strategy: strategy,
		DeployTimeout: 10, DeployBatchSize: &batch, Processes: map[string]int{}, Tags: map[string]map[string]string{"web": {"disk": "ssd"}}}
	for typ, n := range want {
		dep.Processes[typ] = n
	}
	if r.Intn(4) == 0 { // the deployment before this one took a type away, and this one was queued
		dep.Processes["gone"] = 1
	}
	say("%s of %d %v", strategy, batch, dep.Processes)
	made := time.Now().Add(-time.Hour)
	started, scaled := made.Add(time.Duration(r.Intn(2))*time.Minute), made.Add(-time.Minute)
	dep.CreatedAt = &made
	// The worker of a controller from before the claims writes nothing about its run.
	older := r.Intn(6) == 0
	if !older && r.Intn(2) == 0 {
		typ := []string{"agent", "clock", "web", "worker"}[r.Intn(4)]
		if want[typ] = r.Intn(6); typ == "agent" {
			want[typ] = r.Intn(2)
		}
		scaled = made.Add(time.Duration(1+r.Intn(3)) * 30 * time.Second)
		after := !scaled.Before(started)
		if strategy == "one-down-one-up" && after && firstMoved(want, dep.Processes) {
			want[typ]++ // that is what an older worker leaves, see TestTheCountThatAnOlderWorkerLeft
		}
		say("scale %s=%d (after the start %v)", typ, want[typ], after)
	}
	f.formations["old"] = copyFormation(&ct.Formation{AppID: "app", ReleaseID: "old", Processes: want, Tags: dep.Tags, UpdatedAt: &scaled})

	store := &fakeDeployStore{ops: &[]string{}, startedAt: started}
	m := &modelCluster{fakeFormationCluster: f, store: store, dep: dep}
	c := &context{client: m, logger: log15.New(), store: store}
	c.logger.SetHandler(log15.DiscardHandler())
	first = true
	if older {
		first = false
		m.what, m.at, m.written, m.died = "die", 1+r.Intn(12), r.Intn(4) > 0, make(chan struct{})
		done := make(chan error, 1)
		go func(d ct.Deployment) {
			own := copyFormation(&ct.Formation{Processes: d.Processes, Tags: d.Tags})
			d.Processes, d.Tags = own.Processes, own.Tags
			_, err := performDeploy(m, &d)
			done <- err
		}(*dep)
		select {
		case err := <-done:
			if err != nil {
				return strings.Join(said, ", "), first, "the older worker: " + err.Error()
			}
		case <-m.died:
		}
		say("an older worker is gone at %d (written %v)", m.step, m.written)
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
			if typ, n := []string{"clock", "web", "worker"}[r.Intn(3)], r.Intn(7); n > want[typ] {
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
	} else if strategy == "all-at-once" && reflect.DeepEqual(new, wantNew) {
		// The old release could not be stopped after the new one was up: that is not rolled back.
		expect("failed, app release", f.appRelease, "old")
	} else {
		expect("failed, old", old, nonZero(&ct.Formation{Processes: want}))
		expect("failed, new", new, counts{})
		expect("failed, app release", f.appRelease, "old")
		expect("failed, pins", pins("old"), 0)
		expect("failed, tags", f.formations["old"].Tags["web"], map[string]string{"disk": "ssd"})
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
