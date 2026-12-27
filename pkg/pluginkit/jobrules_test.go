package pluginkit

import (
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// unplacedJob is the job that the scheduler makes when the host of a database is lost. It
// needs the volume there, so it gets no host. The schema of older controllers refuses
// "blocked", and they keep it as pending (NEW-220).
func unplacedJob(state ct.JobState, at time.Time) *ct.Job {
	n := int32(1)
	return &ct.Job{UUID: "unplaced", State: state, UpdatedAt: &at, CreatedAt: &at, Restarts: &n}
}

func TestWhichJobsRun(t *testing.T) {
	on := func(host string, state ct.JobState) *ct.Job { return &ct.Job{HostID: host, State: state} }
	for name, tc := range map[string]struct {
		job          *ct.Job
		runs, canRun bool
	}{
		"nil":                     {nil, false, false},
		"up":                      {on("h", ct.JobStateUp), true, true},
		"starting":                {on("h", ct.JobStateStarting), true, true},
		"stopping":                {on("h", ct.JobStateStopping), true, true},
		"pending on a host":       {on("h", ct.JobStatePending), true, true},
		"pending without a host":  {on("", ct.JobStatePending), false, true},
		"blocked":                 {on("", ct.JobStateBlocked), false, true},
		"down":                    {on("h", ct.JobStateDown), false, false},
		"crashed":                 {on("h", ct.JobStateCrashed), false, false},
		"ended without any start": {on("", ct.JobStateDown), false, false},
	} {
		if JobRuns(tc.job) != tc.runs || JobCanRun(tc.job) != tc.canRun {
			t.Errorf("%s: runs %v, can run %v", name, JobRuns(tc.job), JobCanRun(tc.job))
		}
	}
}

// Whatever the job without a host is called, it never ran. It does not hide the last one
// that did, also not when a scale to 0 or a new scheduler has ended it.
func TestAJobWithoutAHostIsNotTheLastOne(t *testing.T) {
	later := noon.Add(time.Minute)
	for _, state := range []ct.JobState{ct.JobStatePending, ct.JobStateBlocked, ct.JobStateDown} {
		jobs := []*ct.Job{lostJob("a", noon), unplacedJob(state, later)}
		if last := LastJob(jobs); last == nil || last.UUID != "a" {
			t.Errorf("%s: the last job is %+v", state, last)
		}
		if !gaveUp(jobs) {
			t.Errorf("%s: the scheduler gave up the host of a", state)
		}
		jobs[1].UpdatedAt = nil
		if !ranLast(Sighting{Job: "a"}, jobs) {
			t.Errorf("%s: the sighting of a does not count", state)
		}
		if seen := NewSighting("100", later, jobs); !seen.RunsOn || seen.Job != "a" {
			t.Errorf("%s: a primary that answers runs on: %+v", state, seen)
		}
	}
	ran := unplacedJob(ct.JobStateDown, later)
	ran.HostID = "h"
	if last := LastJob([]*ct.Job{lostJob("a", noon), ran}); last != ran {
		t.Errorf("a job with a host ran: %+v", last)
	}
}

// A crash loop waits with a pending job without a host too. There the controller saw the
// last run end.
func TestALostHostIsNoCrashLoop(t *testing.T) {
	n := int32(4)
	waits := unplacedJob(ct.JobStatePending, noon)
	waits.Restarts = &n
	if !CrashLoops([]*ct.Job{endedJob("a", noon), waits}) {
		t.Error("it waits for its next start")
	}
	if CrashLoops([]*ct.Job{lostJob("a", noon), waits}) {
		t.Error("its host is lost, so it does not wait for the next start")
	}
}

func TestWaitsAreSaidOnce(t *testing.T) {
	var w Waits
	say := func(n int, why string) bool { return w.Say("fol", why, secs(n)) }
	for n := 0; n <= 60; n += 5 {
		if say(n, "a") {
			t.Fatalf("said after %d s", n)
		}
	}
	if !say(65, "a") || say(70, "a") || say(3000, "a") {
		t.Error("not said once")
	}
	if !say(3005, "b") || say(3010, "a") || say(3015, "b") {
		t.Error("each reason counts once")
	}
	if w.Say("other", "a", secs(3015)) {
		t.Error("the other one has not waited yet")
	}
	w.Over("fol")
	if say(3020, "a") || say(3080, "a") || !say(3085, "a") {
		t.Error("a new wait is said again")
	}
	if !w.Say("other", "a", secs(3085)) {
		t.Error("not said of the other one")
	}
	w.Over("fol")
	if w.Say("other", "a", secs(9000)) {
		t.Error("the wait of the other one is not over")
	}
	w.Reset()
	if w.Say("other", "a", secs(9000)) || !w.Say("other", "a", secs(9061)) {
		t.Error("not forgotten")
	}
}

func TestTheLogOfAJobWithoutAHost(t *testing.T) {
	c := &fakeLogClient{jobs: map[string][]*ct.Job{"db-a": {
		{Type: "db", State: ct.JobStatePending, UUID: "unplaced"},
		{Type: "db", State: ct.JobStateDown, UUID: "ran", HostID: "h"},
	}}}
	if j := RunningJob(c, "db-a", "db"); j != nil {
		t.Errorf("%+v has no log; the one of the app has the last run", j)
	}
}

// The job of a lost host starts again with its host, until the scheduler has ended it. So
// the original is not stopped before that.
func TestAdoptWaitsForTheEndOfAJobWithoutAHost(t *testing.T) {
	for _, state := range []ct.JobState{ct.JobStatePending, ct.JobStateBlocked} {
		fastSteps(t)
		c := newCluster()
		c.unplaced = map[string]ct.JobState{"rel-old": state}
		if _, _, err := testAdoption().Adopt(c, prevID, nextID); err != nil || c.up["old"]["rel-old"] != 0 {
			t.Errorf("%s: %v, %s", state, err, c.state())
		}
		c = newCluster()
		c.unplaced = map[string]ct.JobState{"rel-old": state}
		c.hangs = map[string]bool{"rel-old": true}
		if _, _, err := testAdoption().Adopt(c, prevID, nextID); err == nil {
			t.Errorf("%s: adopted while the original can start again", state)
		}
	}
}
