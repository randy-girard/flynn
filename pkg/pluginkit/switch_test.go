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
	// opened and closed are the releases that clients could find, and those
	// that Served has closed.
	opened, closed map[string]bool
	neverOpens     bool
	n              int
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
	}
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
		if a.ID == ref || a.Name == ref {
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
		for _, a := range c.apps {
			if a.ID != app.ID && a.Name == app.Name {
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
	return c.write("set "+app+" "+rel, func() error { c.current[app] = rel; return nil })
}

func (c *cluster) ScaleAppRelease(app, rel string, o ct.ScaleOptions) error {
	return c.write(fmt.Sprintf("scale %s %s %d", app, rel, o.Processes["db"]), func() error {
		n := o.Processes["db"]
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
	jobs := []*ct.Job{{ID: "before", ReleaseID: "rel-gone", State: ct.JobStateDown}}
	for rel, n := range c.up[app] {
		if n > 0 && !c.crashing[rel] {
			jobs = append(jobs, &ct.Job{ID: "job-" + rel, ReleaseID: rel, State: ct.JobStateUp})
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
		for _, neverOpens := range []bool{false, true} {
			full := newCluster()
			full.neverOpens = neverOpens
			a := primaryAdoption(full)
			if err := run.do(a, full); err != nil || full.state() != run.done {
				t.Fatalf("%v %s", err, full.state())
			}
			for step := range full.ops {
				for _, written := range []bool{false, true} {
					name := fmt.Sprintf("%s opens=%v crash at %q written=%v", kind, !neverOpens, full.ops[step], written)
					c := newCluster()
					c.neverOpens = neverOpens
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
					t.Logf("%s: %s", name, c.state())
					if strings.Count(c.running(), "primary") > 1 {
						t.Errorf("%s: two primaries: %s", name, c.state())
					}
					c.before, c.after = nil, nil
					var found *Switch
					for _, app := range c.apps {
						s, err := SwitchOf(app)
						if err != nil {
							t.Fatal(err)
						}
						if s != nil {
							found = s
						}
					}
					if found == nil {
						if c.state() != stateBefore {
							t.Errorf("%s: no record of %s", name, c.state())
						}
						continue
					}
					kept, err := primaryAdoption(c).Settle(c, found)
					if err != nil {
						t.Errorf("%s: settle: %v", name, err)
					}
					want := stateBefore
					if kept {
						want = run.done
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
