package pluginkit

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// cluster is a controller with jobs. Two instance apps start on it: "old" with
// the name orig-1, a primary, and "new" with the name temp-2, its replica. A
// job registers under the service name of its release.
type cluster struct {
	apps     map[string]*ct.App
	releases map[string]*ct.Release
	current  map[string]string
	up       map[string]map[string]int // app -> release -> processes
	ops      []string
	// before and after run around each write with its op. An error is the answer
	// of the controller, after a write that it did or did not do.
	before, after func(op string) error
	// stuck are the releases whose job does not end, crashing those whose job
	// is down until the scheduler starts it again.
	stuck, crashing map[string]bool
	// unplaced are the states of the jobs that got no host, by release.
	unplaced map[string]ct.JobState
	// hangs are the releases whose job goes on after a scale-down.
	hangs map[string]bool
	// opened and closed are the releases that clients could find, and those
	// that Served has closed.
	opened, closed map[string]bool
	neverOpens     bool
	// deleted are the apps that are gone, listErr is the answer of JobList.
	deleted map[string]bool
	listErr error
	n       int
}

func newCluster() *cluster {
	proc := func(service string) map[string]ct.ProcessType {
		return map[string]ct.ProcessType{"db": {Service: service}}
	}
	system := func() map[string]string { return map[string]string{"flynn-system-app": "true", "keep": "me"} }
	return &cluster{
		apps: map[string]*ct.App{"old": {ID: "old", Name: "orig-1", Meta: system()}, "new": {ID: "new", Name: "temp-2", Meta: system()}},
		releases: map[string]*ct.Release{
			"rel-old": {ID: "rel-old", Env: map[string]string{"ROLE": "primary"}, Processes: proc("orig-1")},
			"rel-new": {ID: "rel-new", Env: map[string]string{"ROLE": "follower"}, Processes: proc("temp-2")},
		},
		current: map[string]string{"old": "rel-old", "new": "rel-new"},
		up:      map[string]map[string]int{"old": {"rel-old": 1}, "new": {"rel-new": 1}},
		stuck:   map[string]bool{},
		opened:  map[string]bool{},
		closed:  map[string]bool{},
		deleted: map[string]bool{},
	}
}

// stamp gives both apps a newer release without a restart, as a role stamp
// does. Their jobs stay on the release from before.
func (c *cluster) stamp() *cluster {
	for app, rel := range map[string]string{"old": "rel-old", "new": "rel-new"} {
		stamped := *c.releases[rel]
		stamped.ID = rel + "-stamp"
		c.releases[stamped.ID], c.current[app] = &stamped, stamped.ID
	}
	return c
}

// deleteApp is what the resource's removal does.
func (c *cluster) deleteApp(app string) {
	c.deleted[app], c.up[app] = true, map[string]int{}
}

// record is the stored switch, or nil.
func (c *cluster) record(t *testing.T) (found *Switch) {
	t.Helper()
	for _, app := range c.apps {
		s, err := SwitchOf(app)
		if err != nil {
			t.Fatal(err)
		}
		if s != nil {
			found = s
		}
	}
	return found
}

func (c *cluster) write(op string, do func() error) error {
	c.ops = append(c.ops, op)
	if c.before != nil {
		if err := c.before(op); err != nil {
			return err
		}
	}
	if err := do(); err != nil {
		return err
	}
	if c.after != nil {
		return c.after(op)
	}
	return nil
}

func (c *cluster) find(ref string) *ct.App {
	for _, a := range c.apps {
		if (a.ID == ref || a.Name == ref) && !c.deleted[a.ID] {
			return a
		}
	}
	return nil
}

func (c *cluster) GetApp(ref string) (*ct.App, error) {
	a := c.find(ref)
	if a == nil {
		return nil, ct.ErrNotFound
	}
	cp := *a
	cp.Meta = map[string]string{}
	for k, v := range a.Meta {
		cp.Meta[k] = v
	}
	return &cp, nil
}

func (c *cluster) UpdateApp(app *ct.App) error {
	return c.write(fmt.Sprintf("update %s %s", app.ID, app.Name), func() error {
		if c.deleted[app.ID] {
			return ct.ErrNotFound
		}
		for _, a := range c.apps {
			if a.ID != app.ID && a.Name == app.Name && !c.deleted[a.ID] {
				return errors.New("name taken")
			}
		}
		cp := *app
		c.apps[app.ID] = &cp
		return nil
	})
}

func (c *cluster) GetAppRelease(ref string) (*ct.Release, error) {
	if a := c.find(ref); a != nil && c.current[a.ID] != "" {
		cp := *c.releases[c.current[a.ID]]
		return &cp, nil
	}
	return nil, ct.ErrNotFound
}

func (c *cluster) GetFormation(app, rel string) (*ct.Formation, error) {
	n, ok := c.up[app][rel]
	if !ok {
		return nil, ct.ErrNotFound
	}
	return &ct.Formation{Processes: map[string]int{"db": n}}, nil
}

func (c *cluster) CreateRelease(app string, rel *ct.Release) error {
	return c.write("create "+app, func() error {
		c.n++
		rel.ID = fmt.Sprintf("rel-next-%d", c.n)
		cp := *rel
		c.releases[rel.ID] = &cp
		return nil
	})
}

func (c *cluster) SetAppRelease(app, rel string) error {
	return c.write("set "+app+" "+rel, func() error {
		if c.deleted[app] {
			return ct.ErrNotFound
		}
		c.current[app] = rel
		return nil
	})
}

func (c *cluster) ScaleAppRelease(app, rel string, o ct.ScaleOptions) error {
	return c.write(fmt.Sprintf("scale %s %s %d", app, rel, o.Processes["db"]), func() error {
		n := o.Processes["db"]
		if c.deleted[app] {
			return ct.ErrNotFound
		}
		if n == 0 && c.stuck[rel] {
			return errors.New("timed out")
		}
		c.up[app][rel] = n
		if n > 0 && !c.neverOpens && !c.closed[rel] {
			c.opened[rel] = true
		}
		return nil
	})
}

func (c *cluster) JobList(app string) ([]*ct.Job, error) {
	if c.listErr != nil {
		return nil, c.listErr
	}
	if c.deleted[app] {
		return nil, ct.ErrNotFound
	}
	jobs := []*ct.Job{{ID: "before", ReleaseID: "rel-gone", State: ct.JobStateDown}}
	for rel, n := range c.up[app] {
		if (n > 0 || c.hangs[rel]) && !c.crashing[rel] {
			job := &ct.Job{ID: "job-" + rel, ReleaseID: rel, State: ct.JobStateUp}
			if state, ok := c.unplaced[rel]; ok {
				job = &ct.Job{UUID: "job-" + rel, ReleaseID: rel, State: state}
			}
			jobs = append(jobs, job)
		}
	}
	return jobs, nil
}

func (c *cluster) FormationList(app string) (out []*ct.Formation, err error) {
	for rel, n := range c.up[app] {
		out = append(out, &ct.Formation{AppID: app, ReleaseID: rel, Processes: map[string]int{"db": n}})
	}
	return out, nil
}

func (c *cluster) running() string {
	var out []string
	for _, app := range []string{"old", "new"} {
		for rel, n := range c.up[app] {
			if n > 0 {
				out = append(out, rel+" as "+c.releases[rel].Processes["db"].Service+" "+c.releases[rel].Env["ROLE"])
			}
		}
	}
	return strings.Join(out, ", ")
}

func (c *cluster) state() string {
	return fmt.Sprintf("old=%s/%s new=%s/%s running: %s", c.apps["old"].Name, c.current["old"], c.apps["new"].Name, c.current["new"], c.running())
}

func (c *cluster) served(s *Switch) (bool, error) {
	if c.before != nil {
		if err := c.before("served"); err != nil {
			return false, err
		}
	}
	if c.opened[s.Next] {
		return true, nil
	}
	c.closed[s.Next] = true
	return false, nil
}

func fastSteps(t *testing.T) {
	t.Helper()
	gone, pause := goneTimeout, stepPause
	t.Cleanup(func() { goneTimeout, stepPause = gone, pause })
	goneTimeout, stepPause = 5*time.Millisecond, time.Millisecond
}

func primaryAdoption(c *cluster) Adoption {
	a := testAdoption()
	a.Resumable = true
	a.Served = c.served
	a.Prepare = func(rel *ct.Release, _ Identity) error { rel.Env["ROLE"] = "primary"; return nil }
	return a
}

const (
	stateBefore  = "old=orig-1/rel-old new=temp-2/rel-new running: rel-old as orig-1 primary, rel-new as temp-2 follower"
	stateAdopted = "old=orig-1-retired1/rel-old new=orig-1/rel-next-1 running: rel-next-1 as orig-1 primary"
	statePromote = "old=orig-1/rel-old new=temp-2/rel-next-1 running: rel-next-1 as temp-2 primary"
)

// DATA-21 (B2): the scale-down wrote the formation and then lost its event
// stream. The original stayed stopped.
func TestAdoptGoesOnWhenOnlyTheAnswerOfTheStopIsLost(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	c.after = func(op string) error {
		if op == "scale old rel-old 0" {
			return errors.New("event stream closed unexpectedly")
		}
		return nil
	}
	if _, _, err := testAdoption().Adopt(c, prevID, nextID); err != nil {
		t.Fatal(err)
	}
	if c.up["old"]["rel-old"] != 0 || c.up["new"]["rel-next-1"] != 1 {
		t.Fatal(c.state())
	}
}

func TestAdoptStartsTheOriginalAgainWhenItsStopFails(t *testing.T) {
	fastSteps(t)
	for _, resumable := range []bool{false, true} {
		c := newCluster()
		c.stuck["rel-old"] = true
		stopped := false
		c.before = func(op string) error {
			switch op {
			case "scale old rel-old 0":
				stopped = true
			case "scale old rel-old 1":
				stopped = false
			}
			return nil
		}
		a := testAdoption()
		a.Resumable = resumable
		_, _, err := a.Adopt(c, prevID, nextID)
		if err == nil || !strings.Contains(err.Error(), "stop orig-1") || errors.Is(err, ErrUnsettled) {
			t.Fatalf("err %v", err)
		}
		if stopped || c.state() != stateBefore || c.apps["old"].Meta[MetaSwitch] != "" {
			t.Fatalf("stopped %v: %s", stopped, c.state())
		}
	}
}

// The primary is between two starts, so it has no job, and the scale-down does
// not reach the controller. The scheduler would start it next to the copy.
func TestAdoptNeedsTheOriginalScaledDown(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	c.crashing = map[string]bool{"rel-old": true}
	c.before = func(op string) error {
		if op == "scale old rel-old 0" {
			return errors.New("controller unavailable")
		}
		return nil
	}
	_, _, err := testAdoption().Adopt(c, prevID, nextID)
	if err == nil || !strings.Contains(err.Error(), "controller unavailable") || c.state() != stateBefore {
		t.Fatalf("%v: %s", err, c.state())
	}
	c.before = nil
	if _, _, err := testAdoption().Adopt(c, prevID, nextID); err != nil || c.up["old"]["rel-old"] != 0 {
		t.Fatalf("%v: %s", err, c.state())
	}
}

// B3 (a): one failed call in the undo left the original with the name and the
// stamp of a retired app, and RetiredReaper deleted it a week later.
func TestAdoptUndoTriesAgain(t *testing.T) {
	fastSteps(t)
	for _, step := range []string{"update new temp-2", "update old orig-1", "set new rel-new", "scale old rel-old 1", "scale new rel-new 1", "scale new rel-next-1 0"} {
		c := newCluster()
		failed := false
		c.before = func(op string) error {
			if op == step && !failed {
				failed = true
				return errors.New("controller unavailable")
			}
			return nil
		}
		a := testAdoption()
		a.Verify = func(Identity) error { return errors.New("not writable") }
		_, _, err := a.Adopt(c, prevID, nextID)
		if err == nil || err.Error() != "not writable" {
			t.Fatalf("%s: err %v", step, err)
		}
		if _, stamped := c.apps["old"].Meta[MetaRetiredAt]; !failed || stamped || c.state() != stateBefore {
			t.Fatalf("%s: failed %v stamped %v: %s", step, failed, stamped, c.state())
		}
	}
}

func TestAdoptSaysWhatTheUndoCouldNotDo(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	c.before = func(op string) error {
		if op == "update new temp-2" {
			return errors.New("controller unavailable")
		}
		return nil
	}
	a := testAdoption()
	a.Verify = func(Identity) error { return errors.New("not writable") }
	_, _, err := a.Adopt(c, prevID, nextID)
	if err == nil || !strings.Contains(err.Error(), "not writable") || !strings.Contains(err.Error(), "rename the new instance back") {
		t.Fatalf("err %v", err)
	}
	if c.up["old"]["rel-old"] != 1 {
		t.Fatalf("the original does not serve: %s", c.state())
	}
}

// S2: the undo started the original although the new instance still ran.
func TestAdoptUndoDoesNotRunBothPrimaries(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	c.neverOpens = true
	c.stuck["rel-next-1"] = true
	a := primaryAdoption(c)
	a.Verify = func(Identity) error { return errors.New("not writable") }
	_, _, err := a.Adopt(c, prevID, nextID)
	if !errors.Is(err, ErrUnsettled) || !strings.Contains(err.Error(), "not writable") || !strings.Contains(err.Error(), "job-rel-next-1") {
		t.Fatalf("err %v", err)
	}
	if c.up["old"]["rel-old"] != 0 {
		t.Fatalf("both run: %s", c.state())
	}
	// The host is back.
	c.stuck = map[string]bool{}
	s, err := SwitchOf(c.apps["old"])
	if err != nil || s == nil {
		t.Fatalf("%v %v", s, err)
	}
	if kept, err := primaryAdoption(c).Settle(c, s); err != nil || kept {
		t.Fatalf("kept %v err %v", kept, err)
	}
	if c.state() != stateBefore || c.apps["old"].Meta[MetaSwitch] != "" {
		t.Fatal(c.state())
	}
}

// B1: clients wrote to the new instance while its check failed.
func TestAdoptKeepsAnInstanceThatClientsUsed(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	a := primaryAdoption(c)
	a.Verify = func(Identity) error { return errors.New("too many connections") }
	retired, adopted, err := a.Adopt(c, prevID, nextID)
	if !errors.Is(err, ErrKept) || !strings.Contains(err.Error(), "too many connections") || retired != "orig-1-retired1" || adopted.App != "orig-1" {
		t.Fatalf("%q %+v %v", retired, adopted, err)
	}
	if c.state() != stateAdopted {
		t.Fatal(c.state())
	}
	if err := a.Done(c, retired); err != nil || c.apps["old"].Meta[MetaSwitch] != "" || c.apps["old"].Meta[MetaRetiredAt] == "" || c.apps["old"].Meta["keep"] != "me" {
		t.Fatalf("%v %v", err, c.apps["old"].Meta)
	}
}

// S5: without the record nobody could settle the switch after a crash.
func TestAdoptChangesNothingWithoutItsRecord(t *testing.T) {
	fastSteps(t)
	for name, setup := range map[string]func(*cluster){
		"not writable": func(c *cluster) { c.before = func(string) error { return errors.New("controller unavailable") } },
		"another switch": func(c *cluster) {
			c.apps["old"].Meta[MetaSwitch] = `{"original":"orig-1","at":"2026-12-25T12:00:00Z"}`
		},
		"unreadable": func(c *cluster) { c.apps["old"].Meta[MetaSwitch] = "2026-12-25T12:00:00Z" },
	} {
		c := newCluster()
		setup(c)
		_, _, err := primaryAdoption(c).Adopt(c, prevID, nextID)
		if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
			t.Fatalf("%s: %v", name, err)
		}
		if c.state() != stateBefore {
			t.Fatalf("%s: %s", name, c.state())
		}
	}
}

// A job that lost its lock must not undo: another job may do that already.
func TestAdoptStopsWhereItIsWithoutItsLock(t *testing.T) {
	fastSteps(t)
	for lostAt := 1; lostAt <= 3; lostAt++ {
		c := newCluster()
		a := primaryAdoption(c)
		checks, ops := 0, 0
		a.Holding = func() error {
			if checks++; checks == lostAt {
				ops = len(c.ops)
				return ErrLockLost
			}
			return nil
		}
		_, _, err := a.Adopt(c, prevID, nextID)
		if !errors.Is(err, ErrUnsettled) || !errors.Is(err, ErrLockLost) {
			t.Fatalf("%d: %v", lostAt, err)
		}
		if len(c.ops) != ops {
			t.Fatalf("%d: went on with %v", lostAt, c.ops[ops:])
		}
		s, err := SwitchOf(c.apps["old"])
		if err != nil || s == nil {
			t.Fatalf("%d: %v %v", lostAt, s, err)
		}
	}
}

// The job on an older release than the current one stops, and an undo starts
// the current one.
func TestAdoptStopsTheRunningRelease(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	c.releases["rel-stamp"] = &ct.Release{ID: "rel-stamp", Env: map[string]string{"ROLE": "primary"}, Processes: c.releases["rel-old"].Processes}
	c.current["old"] = "rel-stamp"
	a := testAdoption()
	a.Stopped = func() error {
		if c.up["old"]["rel-old"] != 0 {
			t.Errorf("still running: %s", c.state())
		}
		return errors.New("not caught up")
	}
	if _, _, err := a.Adopt(c, prevID, nextID); err == nil {
		t.Fatal("no error")
	}
	if want := strings.ReplaceAll(stateBefore, "rel-old", "rel-stamp"); c.state() != want {
		t.Fatal(c.state())
	}
}

// The host of the primary is dead, and the last stamp of the app has not been
// started. The scheduler starts the formation when the host comes back.
func TestPromoteScalesDownADeadOriginal(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	c.releases["rel-stamp"] = &ct.Release{ID: "rel-stamp", Processes: c.releases["rel-old"].Processes}
	c.current["old"] = "rel-stamp"
	c.crashing = map[string]bool{"rel-old": true}
	if err := testAdoption().Promote(c, prevID, nextID); err != nil {
		t.Fatal(err)
	}
	if c.up["old"]["rel-old"] != 0 {
		t.Fatalf("two primaries when the host is back: %s", c.state())
	}
}

func TestPromoteKeepsTheNames(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	a := primaryAdoption(c)
	if err := a.Promote(c, prevID, nextID); err != nil {
		t.Fatal(err)
	}
	if c.state() != statePromote || c.apps["old"].Meta[MetaRetiredAt] != "" {
		t.Fatal(c.state())
	}
	c = newCluster()
	a = primaryAdoption(c)
	if err := a.Promote(c, Identity{}, nextID); err != nil {
		t.Fatal(err)
	}
	if c.up["old"]["rel-old"] != 1 || c.up["new"]["rel-next-1"] != 1 || c.apps["new"].Meta[MetaSwitch] == "" {
		t.Fatal(c.state())
	}
}

func TestUndoStartsTheReplicaOnTheReleaseOfBack(t *testing.T) {
	fastSteps(t)
	for back, want := range map[string]string{
		"rel-again": "old=orig-1/rel-old new=temp-2/rel-again running: rel-old as orig-1 primary, rel-again as temp-2 follower",
		"":          "old=orig-1/rel-old new=temp-2/rel-new running: rel-old as orig-1 primary",
	} {
		c := newCluster()
		c.neverOpens = true
		c.releases["rel-again"] = c.releases["rel-new"]
		a := primaryAdoption(c)
		a.Verify = func(Identity) error { return errors.New("not writable") }
		a.Back = func(*Switch) (string, error) { return back, nil }
		if err := a.Promote(c, prevID, nextID); err == nil || errors.Is(err, ErrUnsettled) {
			t.Fatalf("err %v", err)
		}
		if c.state() != want {
			t.Fatalf("%q: %s", back, c.state())
		}
	}
}

// The API process dies, or loses the controller for good, at each step of a
// switch: before the write, or after the write but before the answer. Then the
// data must be safe, and another process must be able to end the switch.
func TestSwitchSurvivesACrashAtEveryStep(t *testing.T) {
	fastSteps(t)
	errCrash := errors.New("crashed")
	for kind, run := range map[string]struct {
		do   func(Adoption, *cluster) error
		done string
	}{
		"adopt":   {func(a Adoption, c *cluster) error { _, _, err := a.Adopt(c, prevID, nextID); return err }, stateAdopted},
		"promote": {func(a Adoption, c *cluster) error { return a.Promote(c, prevID, nextID) }, statePromote},
	} {
		for _, start := range []struct{ neverOpens, stamped bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
			setup := func() *cluster {
				c := newCluster()
				if start.stamped {
					c.stamp()
				}
				c.neverOpens = start.neverOpens
				return c
			}
			// An undo ends on the current release of each app.
			before, undone, done := setup().state(), stateBefore, run.done
			if start.stamped {
				undone = strings.NewReplacer("rel-old", "rel-old-stamp", "rel-new", "rel-new-stamp").Replace(stateBefore)
				done = strings.Replace(run.done, "rel-old", "rel-old-stamp", 1)
			}
			full := setup()
			a := primaryAdoption(full)
			if err := run.do(a, full); err != nil || full.state() != done {
				t.Fatalf("%v %s", err, full.state())
			}
			for step := range full.ops {
				for _, written := range []bool{false, true} {
					name := fmt.Sprintf("%s opens=%v stamped=%v crash at %q written=%v", kind, !start.neverOpens, start.stamped, full.ops[step], written)
					c := setup()
					n, crashed := 0, false
					c.before = func(op string) error {
						if op != "served" {
							n++
						}
						if n > step+1 || n == step+1 && !written {
							crashed = true
						}
						if crashed {
							return errCrash
						}
						return nil
					}
					c.after = func(string) error {
						if n == step+1 && written {
							crashed = true
							return errCrash
						}
						return nil
					}
					if err := run.do(primaryAdoption(c), c); !errors.Is(err, errCrash) {
						t.Fatalf("%s: err %v", name, err)
					}
					if strings.Count(c.running(), "primary") > 1 {
						t.Errorf("%s: two primaries: %s", name, c.state())
					}
					c.before, c.after = nil, nil
					found := c.record(t)
					if found == nil {
						if c.state() != before {
							t.Errorf("%s: no record of %s", name, c.state())
						}
						continue
					}
					kept, err := primaryAdoption(c).Settle(c, found)
					if err != nil {
						t.Errorf("%s: settle: %v", name, err)
					}
					want := undone
					if kept {
						want = done
					}
					if c.state() != want || kept != c.opened["rel-next-1"] {
						t.Errorf("%s: kept %v: %s", name, kept, c.state())
					}
					if !kept && (c.apps["old"].Meta[MetaSwitch] != "" || c.apps["old"].Meta[MetaRetiredAt] != "") {
						t.Errorf("%s: meta %v", name, c.apps["old"].Meta)
					}
				}
			}
		}
	}
}

// The jobs are on an older release than the current one, and the primary was
// not stopped. An undo that only starts the current release runs two primaries,
// the second one with an empty volume.
func TestUndoStopsTheReleaseFromBefore(t *testing.T) {
	fastSteps(t)
	undone := strings.NewReplacer("rel-old", "rel-old-stamp", "rel-new", "rel-new-stamp").Replace(stateBefore)
	before := newCluster().stamp().state()

	// One failed call is not the end of a stop.
	c := newCluster().stamp()
	failed := false
	c.before = func(op string) error {
		if op == "scale old rel-old 0" && !failed {
			failed = true
			return errors.New("503")
		}
		return nil
	}
	if err := primaryAdoption(c).Promote(c, prevID, nextID); err != nil || c.up["old"]["rel-old"] != 0 {
		t.Fatalf("%v: %s", err, c.state())
	}

	// The controller refuses to stop the primary: it goes on as before.
	for _, resumable := range []bool{false, true} {
		c = newCluster().stamp()
		c.before = func(op string) error {
			if op == "scale old rel-old 0" {
				return errors.New("503")
			}
			return nil
		}
		a := testAdoption()
		a.Resumable = resumable
		_, _, err := a.Adopt(c, prevID, nextID)
		if err == nil || errors.Is(err, ErrUnsettled) != resumable || c.state() != before {
			t.Fatalf("resumable=%v: %v: %s", resumable, err, c.state())
		}
		if !resumable {
			continue
		}
		c.before = nil
		if kept, err := primaryAdoption(c).Settle(c, c.record(t)); kept || err != nil {
			t.Fatalf("kept %v err %v", kept, err)
		}
		if want := strings.ReplaceAll(undone, "rel-new-stamp", "rel-new"); strings.ReplaceAll(c.state(), "rel-new-stamp", "rel-new") != want {
			t.Fatal(c.state())
		}
	}

	// The lock was lost before the first step.
	c = newCluster().stamp()
	a := primaryAdoption(c)
	a.Holding = func() error { return ErrLockLost }
	if err := a.Promote(c, prevID, nextID); !errors.Is(err, ErrUnsettled) {
		t.Fatal(err)
	}
	if kept, err := primaryAdoption(c).Settle(c, c.record(t)); kept || err != nil || c.state() != undone {
		t.Fatalf("kept %v err %v: %s", kept, err, c.state())
	}
}

// The host does not end the old job. A Resumable switch waits for that. Nobody
// comes back to another one, and there the original must serve again.
func TestUndoWhenTheOldJobHangs(t *testing.T) {
	fastSteps(t)
	for _, resumable := range []bool{false, true} {
		c := newCluster().stamp()
		c.hangs = map[string]bool{"rel-old": true}
		a := testAdoption()
		a.Resumable = resumable
		_, _, err := a.Adopt(c, prevID, nextID)
		if err == nil || !strings.Contains(err.Error(), "job-rel-old") || errors.Is(err, ErrUnsettled) != resumable {
			t.Fatal(err)
		}
		want := 1
		if resumable {
			want = 0
		}
		if c.up["old"]["rel-old"] != 0 || c.up["old"]["rel-old-stamp"] != want {
			t.Fatalf("resumable=%v: %s", resumable, c.state())
		}
	}
}

// An app can have jobs on more than one release.
func TestPromoteStopsEveryJobOfTheOriginal(t *testing.T) {
	fastSteps(t)
	c := newCluster().stamp()
	c.up["old"]["rel-old-stamp"] = 1
	failed := map[string]bool{}
	c.before = func(op string) error {
		if strings.HasPrefix(op, "scale old") && !failed[op] {
			failed[op] = true
			return errors.New("503")
		}
		return nil
	}
	if err := primaryAdoption(c).Promote(c, prevID, nextID); err != nil {
		t.Fatal(err)
	}
	if c.up["old"]["rel-old"] != 0 || c.up["old"]["rel-old-stamp"] != 0 {
		t.Fatal(c.state())
	}
}

// Without the list of jobs nobody knows whether the primary has stopped.
func TestPromoteNeedsTheListOfJobs(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	c.after = func(op string) error {
		if op == "scale old rel-old 0" {
			c.listErr = errors.New("jobs unavailable")
		}
		return nil
	}
	err := primaryAdoption(c).Promote(c, prevID, nextID)
	if err == nil || !strings.Contains(err.Error(), "jobs unavailable") || len(c.releases) != 2 {
		t.Fatalf("%v: %s", err, c.state())
	}
}

// The record has to stay until every step of the undo is done.
func TestUndoKeepsTheRecordUntilAllIsDone(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	c.neverOpens = true
	c.before = func(op string) error {
		if op == "update new temp-2" {
			return errors.New("controller unavailable")
		}
		return nil
	}
	a := primaryAdoption(c)
	a.Verify = func(Identity) error { return errors.New("not writable") }
	if _, _, err := a.Adopt(c, prevID, nextID); !errors.Is(err, ErrUnsettled) || c.record(t) == nil {
		t.Fatalf("%v: record %v", err, c.record(t))
	}
	c.before = nil
	if kept, err := primaryAdoption(c).Settle(c, c.record(t)); kept || err != nil || c.state() != stateBefore || c.record(t) != nil {
		t.Fatalf("kept %v err %v: %s", kept, err, c.state())
	}
}

// Another job may undo the switch after this one lost its lock.
func TestUndoStopsWhereItIsWithoutItsLock(t *testing.T) {
	fastSteps(t)
	for at, steps := range map[int][]string{
		0: {"scale new rel-next-1 0"},
		1: {"scale old rel-old 0", "scale new rel-next-1 0"},
		2: {"scale old rel-old 0", "scale new rel-new 0", "scale new rel-next-1 1", "scale old rel-old 0"},
		3: {"scale new rel-new 0", "scale new rel-next-1 1", "scale new rel-new 0"},
	} {
		c := newCluster()
		if at > 0 {
			c.stamp()
		}
		c.neverOpens = true
		lostAt := 0
		c.after = func(op string) error {
			if len(steps) > 0 && op == steps[0] {
				if steps = steps[1:]; len(steps) == 0 {
					lostAt = len(c.ops)
				}
			}
			return nil
		}
		a := primaryAdoption(c)
		a.Verify = func(Identity) error { return errors.New("not writable") }
		a.Holding = func() error {
			if lostAt > 0 {
				return ErrLockLost
			}
			return nil
		}
		if err := a.Promote(c, prevID, nextID); !errors.Is(err, ErrUnsettled) || !errors.Is(err, ErrLockLost) {
			t.Fatal(err)
		}
		if len(c.ops) != lostAt || c.record(t) == nil {
			t.Fatalf("went on with %v: %s", c.ops[lostAt:], c.state())
		}
	}
}

// A restart of one app has its record on that app.
func TestPromoteOfADeletedAppLeavesNothing(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	a := primaryAdoption(c)
	a.Verify = func(Identity) error { c.deleteApp("new"); return errors.New("no answer") }
	if err := a.Promote(c, Identity{}, nextID); err == nil || errors.Is(err, ErrUnsettled) || errors.Is(err, ErrKept) {
		t.Fatalf("err %v", err)
	}
}

// The resource of the new instance is removed during the switch. The original
// is the only copy then, so it has to serve again.
func TestUndoWithoutTheNewApp(t *testing.T) {
	fastSteps(t)
	for kind, do := range map[string]func(Adoption, *cluster) error{
		"adopt":   func(a Adoption, c *cluster) error { _, _, err := a.Adopt(c, prevID, nextID); return err },
		"promote": func(a Adoption, c *cluster) error { return a.Promote(c, prevID, nextID) },
	} {
		for _, at := range []string{"scale old rel-old 0", "create new", "scale new rel-next-1 1"} {
			for _, crash := range []bool{false, true} {
				name := fmt.Sprintf("%s: deleted at %q crash=%v", kind, at, crash)
				c := newCluster()
				crashed := false
				c.after = func(op string) error {
					if op == at {
						c.deleteApp("new")
						crashed = crash
					}
					return nil
				}
				c.before = func(string) error {
					if crashed {
						return errors.New("crashed")
					}
					return nil
				}
				a := primaryAdoption(c)
				a.Verify = func(Identity) error { return errors.New("no answer") }
				if err := do(a, c); err == nil {
					t.Fatalf("%s: no error", name)
				}
				c.before, c.after = nil, nil
				if s := c.record(t); s != nil {
					if !crash {
						t.Errorf("%s: the record is left", name)
					}
					if kept, err := primaryAdoption(c).Settle(c, s); kept || err != nil {
						t.Errorf("%s: kept %v err %v", name, kept, err)
					}
				}
				if app := c.apps["old"]; app.Name != "orig-1" || app.Meta[MetaSwitch] != "" || app.Meta[MetaRetiredAt] != "" || c.running() != "rel-old as orig-1 primary" {
					t.Errorf("%s: %s %v", name, c.state(), app.Meta)
				}
			}
		}
	}
}
