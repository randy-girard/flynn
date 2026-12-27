package pluginkit

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// jobsRig is a sampler and a watch that ask one controller for the jobs of db.
type jobsRig struct {
	Sightings
	asked  atomic.Int32
	answer func(n int) ([]*ct.Job, error) // of the nth question
}

func (r *jobsRig) list() ([]*ct.Job, error) { return r.answer(int(r.asked.Add(1))) }

func (r *jobsRig) sample() {
	r.Watch("db", "x:1", r.list, time.Now, func(string) (string, error) { return "1", nil })
}

// want is what the watch gets, by the ID of the only job, and how often the controller
// was asked by then.
func (r *jobsRig) want(t *testing.T, job string, asked int) {
	t.Helper()
	jobs, err := r.Jobs("db", r.list)
	if err != nil || len(jobs) != 1 || jobs[0].ID != job {
		t.Errorf("the watch got %v %v, want job %s", jobs, err, job)
	}
	if got := int(r.asked.Load()); got != asked {
		t.Errorf("the controller was asked %d times, want %d", got, asked)
	}
}

func nthJob(n int) ([]*ct.Job, error) {
	return []*ct.Job{{ID: string(rune('0' + n)), State: ct.JobStateUp}}, nil
}

func sharedFor(t *testing.T, d time.Duration) {
	was := jobsShared
	jobsShared = d
	t.Cleanup(func() { jobsShared = was })
}

// The sampler and the watch of a process ask for the same jobs in the same tick
// (NEW-210).
func TestTheWatchTakesTheJobsOfTheSampler(t *testing.T) {
	sharedFor(t, time.Hour)
	r := &jobsRig{answer: nthJob}
	r.want(t, "1", 1) // no sample yet
	r.sample()
	r.want(t, "2", 2)
	r.want(t, "3", 3) // Each answer counts for one look: the next one is a later look.
	r.sample()
	r.sample()
	r.want(t, "5", 5)
}

func TestTheWatchTakesNoOldJobs(t *testing.T) {
	sharedFor(t, time.Millisecond)
	r := &jobsRig{answer: nthJob}
	r.sample()
	time.Sleep(5 * time.Millisecond)
	r.want(t, "2", 2)
}

func TestTheWatchAsksWhenTheSamplerGotNoAnswer(t *testing.T) {
	sharedFor(t, time.Hour)
	r := &jobsRig{answer: func(n int) ([]*ct.Job, error) {
		if n == 1 {
			return nil, errors.New("503")
		}
		return nthJob(n)
	}}
	r.sample()
	r.want(t, "2", 2)
}

// The two begin at the same time, so the answer is often still due.
func TestTheWatchWaitsForTheJobsOfTheSampler(t *testing.T) {
	for _, hangs := range []bool{false, true} {
		sharedFor(t, 50*time.Millisecond)
		if !hangs {
			sharedFor(t, time.Hour)
		}
		began, answer := make(chan struct{}), make(chan struct{})
		r := &jobsRig{answer: func(n int) ([]*ct.Job, error) {
			if n == 1 {
				close(began)
				<-answer
			}
			return nthJob(n)
		}}
		sampled := make(chan struct{})
		go func() { r.sample(); close(sampled) }()
		<-began
		if hangs {
			r.want(t, "2", 2) // A failover does not come later because the sampler hangs.
			close(answer)
		} else {
			time.AfterFunc(20*time.Millisecond, func() { close(answer) })
			r.want(t, "1", 1)
		}
		<-sampled
	}
}

// What nobody took goes away with the instance.
func TestJobsOfAGoneInstanceAreForgotten(t *testing.T) {
	sharedFor(t, time.Millisecond)
	r := &jobsRig{answer: nthJob}
	r.sample()
	time.Sleep(5 * time.Millisecond)
	if err := r.Sample(func() []Primary { return nil }, time.Now); err != nil || len(r.listed) != 0 {
		t.Errorf("kept %v %v", r.listed, err)
	}
}
