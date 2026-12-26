package pluginkit_test

import (
	"strings"
	"testing"
	"time"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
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

// ended is how a run that Start got ends.
func ended(run Run, state, message string) Run {
	run.State, run.Message = state, message
	return run
}

func TestEveryJobSeesHowARunGoes(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	a, b := runsOf(d, "10.1.0.1:3000", time.Hour), runsOf(d, "10.1.0.2:3000", time.Hour)
	if run := mustGet(t, b, "foo-1"); run.State != "" {
		t.Fatalf("before the first run: %+v", run)
	}
	first := Run{Target: 3, Previous: 1, Message: "2 is an even number", Order: 1}
	end := a.Start("foo-1", first)
	for name, r := range map[string]*Runs{"the job itself": a, "the other job": b} {
		run := mustGet(t, r, "foo-1")
		if run.State != RunRunning || run.Target != 3 || run.Previous != 1 || run.Message != "2 is an even number" || run.Started.IsZero() || !run.Ended.IsZero() {
			t.Errorf("%s: %+v", name, run)
		}
		if run := mustGet(t, r, "foo-2"); run.State != "" {
			t.Errorf("%s has a run of another resource: %+v", name, run)
		}
	}
	end(ended(first, RunFailed, "node 3 did not join"))
	for name, r := range map[string]*Runs{"the job itself": a, "the other job": b} {
		if run := mustGet(t, r, "foo-1"); run.State != RunFailed || run.Message != "node 3 did not join" || run.Target != 3 || run.Ended.Before(run.Started) {
			t.Errorf("%s after the end: %+v", name, run)
		}
	}
	// The next run of the other job counts, also while the old one is still kept.
	second := Run{Target: 2, Previous: 1, Order: 2}
	end = b.Start("foo-1", second)
	if run := mustGet(t, a, "foo-1"); run.State != RunRunning || run.Target != 2 {
		t.Fatalf("next run: %+v", run)
	}
	end(ended(second, RunDone, ""))
	if run := mustGet(t, a, "foo-1"); run.State != RunDone || run.Message != "" {
		t.Fatalf("next run after the end: %+v", run)
	}
}

// NEW-156: the end of a run came after the start of the next one and took its place.
func TestAnOldRunDoesNotTakeThePlaceOfTheNextOne(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	a, b := runsOf(d, "10.1.0.1:3000", 30*time.Millisecond), runsOf(d, "10.1.0.2:3000", time.Hour)
	first := Run{Target: 2, Order: 1}
	end := a.Start("foo-1", first)
	a.Start("foo-1", Run{Target: 3, Order: 2})
	end(ended(first, RunDone, ""))
	time.Sleep(60 * time.Millisecond) // An ended run is forgotten after a while.
	for name, r := range map[string]*Runs{"the job itself": a, "the other job": b} {
		if run := mustGet(t, r, "foo-1"); run.State != RunRunning || run.Target != 3 {
			t.Errorf("%s: %+v", name, run)
		}
	}
}

// NEW-156: two hosts do not have the same time, so the order comes from the lock.
func TestTheLastRunIsTheOneWithTheLastLock(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	a, b := runsOf(d, "10.1.0.1:3000", time.Hour), runsOf(d, "10.1.0.2:3000", time.Hour)
	// The clock of a is behind, so its later run looks older.
	later, earlier := Run{Target: 3, Order: 8}, Run{Target: 2, Order: 5}
	a.Start("foo-1", later)(ended(later, RunFailed, "node 3 did not join"))
	b.Start("foo-1", earlier)(ended(earlier, RunDone, ""))
	for name, r := range map[string]*Runs{"a": a, "b": b} {
		if run := mustGet(t, r, "foo-1"); run.Order != 8 || run.State != RunFailed {
			t.Errorf("%s: %+v", name, run)
		}
	}
	// Neither does it count that one still says running: its job lost the lock.
	b.Start("foo-1", earlier)
	for name, r := range map[string]*Runs{"a": a, "b": b} {
		if run := mustGet(t, r, "foo-1"); run.Order != 8 {
			t.Errorf("%s: %+v", name, run)
		}
	}
}

func TestLocksHaveAnOrder(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	var last uint64
	for _, addr := range []string{"10.1.0.1:3000", "10.1.0.2:3000", "10.1.0.1:3000"} {
		lock, err := NewLocksWith("foo-plugin-locks", d, addr, time.Second, time.Millisecond).Acquire("foo-1")
		if err != nil {
			t.Fatal(err)
		}
		if lock.Index() <= last {
			t.Fatalf("%d after %d", lock.Index(), last)
		}
		last = lock.Index()
		lock.Release()
	}
}

// Nobody can agree to a text that does not have all of it.
func TestAQuestionThatIsCutOffIsNoQuestion(t *testing.T) {
	r := NewRunsWith("", nil, "", time.Hour)
	for _, tc := range []struct {
		message string
		confirm string
	}{{"node 3 has rows", "hash"}, {strings.Repeat("node 3 has rows. ", 1000), ""}} {
		r.Start("foo-1", Run{Target: 2})(Run{State: RunFailed, Message: tc.message, Confirm: "hash"})
		if run := mustGet(t, r, "foo-1"); run.Confirm != tc.confirm || (tc.confirm == "") != strings.HasSuffix(run.Message, "…") {
			t.Errorf("%d bytes: %+v", len(tc.message), run)
		}
	}
}

// A discoverd that hangs does not hold up the scale.
func TestAStartDoesNotWaitForDiscoverd(t *testing.T) {
	defer SetRunShareWait(20 * time.Millisecond)()
	h := &hangingDiscoverd{release: make(chan struct{})}
	defer close(h.release)
	r := NewRunsWith("foo-plugin-scales", h, "10.1.0.1:3000", time.Hour)
	started := make(chan struct{})
	go func() {
		r.Start("foo-1", Run{Target: 3})
		close(started)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("it waits")
	}
}

type hangingDiscoverd struct {
	pluginkittest.Discoverd
	release chan struct{}
}

func (h *hangingDiscoverd) Register(service string, inst *discoverd.Instance) (discoverd.Heartbeater, error) {
	<-h.release
	return h.Discoverd.Register(service, inst)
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
	a.Start("foo-1", Run{Target: 3})(Run{State: RunDone})
	next := a.Start("foo-1", Run{Target: 5})
	time.Sleep(60 * time.Millisecond)
	if run := mustGet(t, a, "foo-1"); run.Target != 5 || run.State != RunRunning {
		t.Fatalf("the end of the old run took the new one away: %+v", run)
	}
	next(Run{State: RunDone})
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
	// The start is tried again until the other job sees it.
	for deadline := time.Now().Add(10 * time.Second); mustGet(t, b, "foo-1").State != RunRunning; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the other job never hears of the run")
		}
	}
	end(Run{State: RunFailed, Message: strings.Repeat("é", 4000)})
	run := mustGet(t, b, "foo-1")
	if run.State != RunFailed || len(run.Message) > 4010 || !strings.HasPrefix(run.Message, "éé") || strings.Contains(run.Message, "\ufffd") {
		t.Fatalf("the end after discoverd came back: %s %d bytes", run.State, len(run.Message))
	}
}

func TestRunsOfOneProcess(t *testing.T) {
	r := NewRunsWith("", nil, "", time.Hour)
	end := r.Start("foo-1", Run{Target: 3})
	if run := mustGet(t, r, "foo-1"); run.State != RunRunning {
		t.Fatalf("%+v", run)
	}
	end(Run{State: RunDone})
	if run := mustGet(t, r, "foo-1"); run.State != RunDone {
		t.Fatalf("%+v", run)
	}
}
