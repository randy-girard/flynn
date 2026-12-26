package pluginkit

import (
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
}
