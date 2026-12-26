package pluginkit

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

const (
	stateRestarted = "old=orig-1/rel-next-1 new=temp-2/rel-new running: rel-next-1 as orig-1 primary, rel-new as temp-2 follower"
	stateStamped   = "old=orig-1/rel-old-stamp new=temp-2/rel-new-stamp running: rel-old-stamp as orig-1 primary, rel-new as temp-2 follower"
)

// inPlace restarts the primary of c. It serves when a release that is not in
// c.closed runs.
func inPlace(c *cluster) InPlace {
	return InPlace{
		ProcessName: "db", Scale: ct.ScaleOptions{Processes: map[string]int{"db": 1}}, Wait: 3 * time.Millisecond,
		Prepare: func(rel *ct.Release) error { rel.Env["IMAGE"] = "new"; return nil },
		Role:    func(rel *ct.Release) string { return rel.Env["ROLE"] },
		Serves: func() error {
			for rel, n := range c.up["old"] {
				if n > 0 && !c.closed[rel] {
					return nil
				}
			}
			return errors.New("no answer")
		},
	}
}

func TestInPlaceRestarts(t *testing.T) {
	fastSteps(t)
	for _, stamped := range []bool{false, true} {
		c := newCluster()
		if stamped {
			c.stamp()
		}
		if err := inPlace(c).Restart(c, "orig-1"); err != nil {
			t.Fatal(err)
		}
		if got := strings.Replace(c.state(), "rel-new-stamp", "rel-new", 1); got != stateRestarted || c.releases["rel-next-1"].Env["IMAGE"] != "new" || c.record(t) != nil {
			t.Errorf("stamped %v: %s, record %+v", stamped, c.state(), c.record(t))
		}
		if len(c.apps["old"].Meta) != 2 {
			t.Errorf("meta %v", c.apps["old"].Meta)
		}
	}
	if err := inPlace(newCluster()).Restart(newCluster(), "gone"); !errors.Is(err, ct.ErrNotFound) {
		t.Error(err)
	}
}

// An engine does not answer in its first moments.
func TestInPlaceWaitsUntilItServes(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	p := inPlace(c)
	serves, asked := p.Serves, 0
	p.Wait = time.Minute
	p.Serves = func() error {
		if asked++; asked < 3 {
			return errors.New("it starts")
		}
		return serves()
	}
	if err := p.Restart(c, "orig-1"); err != nil || asked != 3 || c.state() != stateRestarted {
		t.Errorf("err %v after %d questions, %s", err, asked, c.state())
	}
}

// The instance has no other copy: when the new release does not start, or
// starts and does not serve, the old one has to run again.
func TestInPlaceGoesBack(t *testing.T) {
	fastSteps(t)
	refused := errors.New("503")
	for name, breaks := range map[string]func(*cluster){
		"does not start": func(c *cluster) {
			c.before = func(op string) error {
				if op == "scale old rel-next-1 1" {
					return refused
				}
				return nil
			}
		},
		"does not serve": func(c *cluster) { c.closed["rel-next-1"] = true },
		"the stream of the start breaks, and it does not serve": func(c *cluster) {
			c.closed["rel-next-1"] = true
			c.after = func(op string) error {
				if op == "scale old rel-next-1 1" {
					return refused
				}
				return nil
			}
		},
	} {
		c := newCluster()
		breaks(c)
		err := inPlace(c).Restart(c, "orig-1")
		if err == nil || !errors.Is(err, refused) && !strings.Contains(err.Error(), "did not serve within 3ms on its new release: no answer") {
			t.Errorf("%s: err %v", name, err)
		}
		if c.state() != stateBefore || c.record(t) != nil {
			t.Errorf("%s: %s, record %+v", name, c.state(), c.record(t))
		}
	}
}

// Only the answer of the start is lost. The instance serves, so it stays.
func TestInPlaceKeepsAnInstanceThatServes(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	c.after = func(op string) error {
		if op == "scale old rel-next-1 1" {
			return errors.New("the stream broke")
		}
		return nil
	}
	if err := inPlace(c).Restart(c, "orig-1"); err != nil || c.state() != stateRestarted || c.record(t) != nil {
		t.Errorf("%v: %s", err, c.state())
	}
}

// A process dies at each step, before or after the write. Another one ends the
// restart, and exactly one job runs.
func TestInPlaceSettlesAfterACrashAtEveryStep(t *testing.T) {
	fastSteps(t)
	errCrash := errors.New("crashed")
	full := newCluster()
	if err := inPlace(full).Restart(full, "orig-1"); err != nil {
		t.Fatal(err)
	}
	recorded := 0
	for step := range full.ops {
		for _, written := range []bool{false, true} {
			name := fmt.Sprintf("crash at %q written=%v", full.ops[step], written)
			c := newCluster()
			n, crashed := 0, false
			c.before = func(string) error {
				n++
				if crashed = crashed || n > step+1 || n == step+1 && !written; crashed {
					return errCrash
				}
				return nil
			}
			c.after = func(string) error {
				if crashed = n == step+1 && written; crashed {
					return errCrash
				}
				return nil
			}
			p := inPlace(c)
			p.Holding = func() error { // The lock is lost with the process.
				if crashed {
					return errCrash
				}
				return nil
			}
			err := p.Restart(c, "orig-1")
			if !errors.Is(err, errCrash) {
				t.Fatalf("%s: %v", name, err)
			}
			c.before, c.after = nil, nil
			if c.record(t) != nil {
				recorded++
			}
			if err := inPlace(c).Settle(c, "orig-1"); err != nil {
				t.Errorf("%s: settle: %v", name, err)
			}
			if got := c.state(); got != stateBefore && got != stateRestarted || c.record(t) != nil {
				t.Errorf("%s: %s, record %+v", name, got, c.record(t))
			}
		}
	}
	if recorded < len(full.ops) {
		t.Errorf("only %d of %d crashes left a record", recorded, 2*len(full.ops))
	}
}

// diesAfterTheStart is a cluster whose primary was started on its new release by
// a process that died before it asked whether the primary serves.
func diesAfterTheStart(t *testing.T, restart func(*cluster) InPlace) *cluster {
	t.Helper()
	c := newCluster()
	died := errors.New("died")
	c.after = func(op string) error {
		if op == "scale old rel-next-1 1" {
			c.before = func(string) error { return died }
			return died
		}
		return nil
	}
	p := restart(c)
	p.Holding = func() error { // The lock is lost with the process.
		if c.before != nil {
			return died
		}
		return nil
	}
	if err := p.Restart(c, "orig-1"); !errors.Is(err, died) || c.up["old"]["rel-next-1"] != 1 || c.record(t) == nil {
		t.Fatalf("%v, %s", err, c.state())
	}
	c.before, c.after = nil, nil
	return c
}

// halfWay is a cluster whose primary was stopped for a restart that never came.
func halfWay(t *testing.T) *cluster {
	t.Helper()
	c := newCluster()
	lost := errors.New("lost")
	c.before = func(op string) error {
		if strings.HasPrefix(op, "create") {
			return lost
		}
		return nil
	}
	p := inPlace(c)
	p.Holding = func() error {
		if c.up["old"]["rel-old"] == 0 && len(c.ops) > 2 {
			return lost
		}
		return nil
	}
	if err := p.Restart(c, "orig-1"); !errors.Is(err, ErrUnsettled) || c.up["old"]["rel-old"] != 0 || c.record(t) == nil {
		t.Fatalf("%v: %s", err, c.state())
	}
	c.before = nil
	return c
}

// The process dies while the instance starts on the new release. The next one asked
// once, got no answer and went back to the old release, which is one more restart
// of an instance that has no other copy. It has the time that Restart gives it.
func TestInPlaceSettleWaitsForAStart(t *testing.T) {
	fastSteps(t)
	for name, tc := range map[string]struct {
		age  time.Duration // of the restart, when somebody settles it
		want string
	}{
		"it starts":              {time.Minute, ""},
		"it does not start":      {2 * time.Hour, stateBefore},
		"the clock was far away": {-2 * time.Hour, stateBefore},
	} {
		slow := func(c *cluster) InPlace {
			c.closed["rel-next-1"] = true
			p := inPlace(c)
			p.Wait = time.Hour
			return p
		}
		c := diesAfterTheStart(t, slow)
		p := slow(c)
		c.rewrite(t, func(s *Switch) { s.At = time.Now().Add(-tc.age) })
		c.ops = nil
		err := p.Settle(c, "orig-1")
		if tc.want != "" {
			if err != nil || c.state() != tc.want || c.record(t) != nil {
				t.Errorf("%s: %v, %s, record %+v", name, err, c.state(), c.record(t))
			}
			continue
		}
		if !errors.Is(err, ErrUnsettled) || !strings.Contains(err.Error(), "no answer") || len(c.ops) != 0 || c.record(t) == nil {
			t.Errorf("%s: %v, ops %q, record %+v", name, err, c.ops, c.record(t))
		}
		delete(c.closed, "rel-next-1")
		if err := p.Settle(c, "orig-1"); err != nil || c.state() != stateRestarted || c.record(t) != nil {
			t.Errorf("%s: later: %v, %s", name, err, c.state())
		}
	}
	// Nothing starts, so there is nothing to wait for.
	c := halfWay(t)
	p := inPlace(c)
	p.Wait = time.Hour
	if err := p.Settle(c, "orig-1"); err != nil || c.state() != stateBefore || c.record(t) != nil {
		t.Errorf("it was stopped only: %v, %s", err, c.state())
	}
}

func TestInPlaceDoesNotStartADeposedPrimary(t *testing.T) {
	fastSteps(t)
	c := halfWay(t)
	c.stamp()
	c.releases["rel-old-stamp"].Env = map[string]string{"ROLE": "deposed"}
	c.ops = nil
	if err := inPlace(c).Settle(c, "orig-1"); err != nil || c.record(t) != nil {
		t.Fatalf("%v, record %+v", err, c.record(t))
	}
	if strings.Contains(strings.Join(c.ops, "\n"), "scale old") || c.current["old"] != "rel-old-stamp" {
		t.Errorf("ops %q: %s", c.ops, c.state())
	}
}

// Another change stamped the release, and the instance still has its role.
func TestInPlaceStartsTheReleaseOfNow(t *testing.T) {
	fastSteps(t)
	c := halfWay(t)
	c.stamp()
	if err := inPlace(c).Settle(c, "orig-1"); err != nil || c.state() != stateStamped || c.record(t) != nil {
		t.Errorf("%v: %s", err, c.state())
	}
}

func TestInPlaceSettlesOnlyItsOwnRecord(t *testing.T) {
	fastSteps(t)
	c := newCluster()
	a := primaryAdoption(c)
	if err := a.Promote(c, prevID, nextID); err != nil { // The record stays until Done.
		t.Fatal(err)
	}
	before := c.state()
	if err := inPlace(c).Settle(c, "orig-1"); !errors.Is(err, ErrUnsettled) || c.record(t) == nil || c.state() != before {
		t.Errorf("%v: %s", err, c.state())
	}
	if err := inPlace(c).Restart(c, "orig-1"); err == nil || !strings.Contains(err.Error(), "nothing was changed") || c.state() != before {
		t.Errorf("%v: %s", err, c.state())
	}
	for _, app := range []string{"temp-2", "gone"} {
		if err := inPlace(c).Settle(c, app); err != nil {
			t.Errorf("%s: %v", app, err)
		}
	}
	for what, change := range map[string]func(*Switch){
		"with an original":  func(s *Switch) { s.Original = "orig-1" },
		"about another app": func(s *Switch) { s.New.App = "new" },
	} {
		c := halfWay(t)
		c.rewrite(t, change)
		c.ops = nil
		if err := inPlace(c).Settle(c, "orig-1"); !errors.Is(err, ErrUnsettled) || len(c.ops) != 0 {
			t.Errorf("a record %s: %v, ops %q", what, err, c.ops)
		}
	}
}

// rewrite changes the stored record of c.
func (c *cluster) rewrite(t *testing.T, change func(*Switch)) {
	t.Helper()
	s := c.record(t)
	change(s)
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	c.apps["old"].Meta[MetaSwitch] = string(raw)
}

// The process dies after the start, and the instance gets a newer release before
// somebody settles the restart: a stamp of its role, which the job does not run
// on, or a deploy, which it does. It serves, so nothing is stopped or started.
func TestInPlaceSettleKeepsWhatServes(t *testing.T) {
	fastSteps(t)
	for name, deployed := range map[string]bool{"a stamp": false, "a deploy": true} {
		c := diesAfterTheStart(t, inPlace)
		now := *c.releases["rel-next-1"]
		now.ID = "rel-now"
		c.releases[now.ID], c.current["old"] = &now, now.ID
		running := "rel-next-1"
		if deployed {
			running = now.ID
			c.up["old"] = map[string]int{"rel-next-1": 0, now.ID: 1}
		}
		c.ops = nil
		if err := inPlace(c).Settle(c, "orig-1"); err != nil || c.record(t) != nil {
			t.Errorf("%s: %v, record %+v", name, err, c.record(t))
		}
		if c.up["old"][running] != 1 || strings.Contains(strings.Join(c.ops, "\n"), "scale") {
			t.Errorf("%s: ops %q, %s", name, c.ops, c.state())
		}
	}
}

// Something answers for an instance that is stopped, for example a job that its
// host still has to end. The instance has to start all the same.
func TestInPlaceSettleStartsWhatIsStopped(t *testing.T) {
	fastSteps(t)
	c := halfWay(t)
	p := inPlace(c)
	p.Serves = func() error { return nil }
	if err := p.Settle(c, "orig-1"); err != nil || c.state() != stateBefore || c.record(t) != nil {
		t.Errorf("%v: %s", err, c.state())
	}
}

// lastRelease does not answer after the first read of a release.
type lastRelease struct {
	*cluster
	reads int
}

func (c *lastRelease) GetAppRelease(app string) (*ct.Release, error) {
	if c.reads++; c.reads > 1 {
		return nil, errors.New("503")
	}
	return c.cluster.GetAppRelease(app)
}

// Without its release nobody knows whether the instance serves. It may, so it is
// not stopped.
func TestInPlaceSettleNeedsTheRelease(t *testing.T) {
	fastSteps(t)
	c := diesAfterTheStart(t, inPlace)
	c.ops = nil
	if err := inPlace(c).Settle(&lastRelease{cluster: c}, "orig-1"); !errors.Is(err, ErrUnsettled) || len(c.ops) != 0 || c.record(t) == nil {
		t.Errorf("%v, ops %q, record %+v", err, c.ops, c.record(t))
	}
}
