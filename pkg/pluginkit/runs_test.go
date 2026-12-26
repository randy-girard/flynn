package pluginkit_test

import (
	"strings"
	"testing"
	"time"

	. "github.com/randy-girard/flynn/pkg/pluginkit"
	"github.com/randy-girard/flynn/pkg/pluginkit/pluginkittest"
)

func runsOf(d *pluginkittest.Discoverd, addr string, keep time.Duration) *Runs {
	return NewRunsWith("foo-plugin-scales", d, addr, keep)
}

func mustGet(t *testing.T, r *Runs, resource string) Run {
	t.Helper()
	run, err := r.Get(resource)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func TestEveryJobSeesHowARunGoes(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	a, b := runsOf(d, "10.1.0.1:3000", time.Hour), runsOf(d, "10.1.0.2:3000", time.Hour)
	if run := mustGet(t, b, "foo-1"); run.State != "" {
		t.Fatalf("before the first run: %+v", run)
	}
	end := a.Start("foo-1", Run{Target: 3, Previous: 1, Message: "2 is an even number"})
	for name, r := range map[string]*Runs{"the job itself": a, "the other job": b} {
		run := mustGet(t, r, "foo-1")
		if run.State != RunRunning || run.Target != 3 || run.Previous != 1 || run.Message != "2 is an even number" || run.Started.IsZero() {
			t.Errorf("%s: %+v", name, run)
		}
		if run := mustGet(t, r, "foo-2"); run.State != "" {
			t.Errorf("%s has a run of another resource: %+v", name, run)
		}
	}
	end(RunFailed, "node 3 did not join")
	for name, r := range map[string]*Runs{"the job itself": a, "the other job": b} {
		if run := mustGet(t, r, "foo-1"); run.State != RunFailed || run.Message != "node 3 did not join" || run.Target != 3 {
			t.Errorf("%s after the end: %+v", name, run)
		}
	}
	// The next run of the other job counts, also while the old one is still kept.
	end = b.Start("foo-1", Run{Target: 2, Previous: 1})
	if run := mustGet(t, a, "foo-1"); run.State != RunRunning || run.Target != 2 {
		t.Fatalf("next run: %+v", run)
	}
	end(RunDone, "")
	if run := mustGet(t, a, "foo-1"); run.State != RunDone || run.Message != "" {
		t.Fatalf("next run after the end: %+v", run)
	}
}

func TestARunGoesWithItsJob(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	a, b := runsOf(d, "10.1.0.1:3000", time.Hour), runsOf(d, "10.1.0.2:3000", time.Hour)
	a.Start("foo-1", Run{Target: 3})
	d.Expire("foo-plugin-scales", "10.1.0.1:3000")
	if run := mustGet(t, b, "foo-1"); run.State != "" {
		t.Fatalf("the job is gone, its run is not: %+v", run)
	}
}

func TestAnEndedRunIsForgottenLater(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	a := runsOf(d, "10.1.0.1:3000", 20*time.Millisecond)
	a.Start("foo-1", Run{Target: 3})(RunDone, "")
	next := a.Start("foo-1", Run{Target: 5})
	time.Sleep(60 * time.Millisecond)
	if run := mustGet(t, a, "foo-1"); run.Target != 5 || run.State != RunRunning {
		t.Fatalf("the end of the old run took the new one away: %+v", run)
	}
	next(RunDone, "")
	deadline := time.Now().Add(5 * time.Second)
	for mustGet(t, a, "foo-1").State != "" {
		if time.Now().After(deadline) {
			t.Fatal("the run stays")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if list, err := d.Instances("foo-plugin-scales"); err != nil || len(list) != 0 {
		t.Fatalf("left in discoverd: %v %v", list, err)
	}
}

// Without discoverd the job that does the work still knows about it. The others
// say that they cannot tell, which is not the same as "nothing runs".
func TestRunsWithoutDiscoverd(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	a, b := runsOf(d, "10.1.0.1:3000", time.Hour), runsOf(d, "10.1.0.2:3000", time.Hour)
	d.SetDown(true)
	end := a.Start("foo-1", Run{Target: 3})
	if run, err := a.Get("foo-1"); err != nil || run.State != RunRunning {
		t.Fatalf("%+v %v", run, err)
	}
	if _, err := b.Get("foo-1"); err == nil {
		t.Fatal("the other job says that nothing runs")
	}
	d.SetDown(false)
	end(RunFailed, strings.Repeat("é", 2000))
	run := mustGet(t, b, "foo-1")
	if run.State != RunFailed || len(run.Message) > 1000 || !strings.HasPrefix(run.Message, "éé") || strings.Contains(run.Message, "\ufffd") {
		t.Fatalf("the end after discoverd came back: %s %d bytes", run.State, len(run.Message))
	}
}

func TestRunsOfOneProcess(t *testing.T) {
	r := NewRunsWith("", nil, "", time.Hour)
	end := r.Start("foo-1", Run{Target: 3})
	if run := mustGet(t, r, "foo-1"); run.State != RunRunning {
		t.Fatalf("%+v", run)
	}
	end(RunDone, "")
	if run := mustGet(t, r, "foo-1"); run.State != RunDone {
		t.Fatalf("%+v", run)
	}
}
