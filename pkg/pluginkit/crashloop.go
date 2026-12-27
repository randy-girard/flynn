package pluginkit

import (
	"errors"
	"slices"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

const (
	// crashRestarts is how many times in a row the scheduler has restarted a primary that
	// counts as crash-looping. The first five restarts follow at once, so such a primary
	// waits for its next start only from the fifth on.
	crashRestarts = 3

	// crashQuiet is how long no process has got a position from it.
	crashQuiet = 2 * time.Minute

	// crashSettle is how long the job has to wait already: what another process read in the
	// last run is stored by then.
	crashSettle = 10 * time.Second
)

// CrashLoops is whether the primary that has jobs ends again and again, and does not run
// now: its job waits for the next start, and the scheduler has restarted it at least three
// times in a row. The scheduler does not count the end of a job that was stopped by a
// scale, a deploy or its periodic restart, and counts anew after a run of five minutes. A
// job without that number, from an older controller, is no crash loop. Neither is one whose
// last run nobody saw end: its host is lost, and the job waits for that.
//
// It is false while the job runs. A primary that starts can need long for its recovery, and
// one that stays up and does not answer is another case.
func CrashLoops(jobs []*ct.Job) bool {
	job := presentJob(jobs)
	return restarts(job) >= crashRestarts && job.State == ct.JobStatePending && !gaveUp(jobs)
}

func restarts(job *ct.Job) int {
	if job == nil || job.Restarts == nil {
		return 0
	}
	return int(*job.Restarts)
}

// presentJob is the job of jobs that runs, or is about to. With two of them it is nil.
func presentJob(jobs []*ct.Job) (present *ct.Job) {
	for _, j := range jobs {
		if !JobWaits(j) {
			continue
		}
		if present != nil {
			return nil
		}
		present = j
	}
	return present
}

// ErrNoCrashLoop is the answer of CrashLoop and CrashFailover for a primary that runs, or
// that somebody changes.
var ErrNoCrashLoop = errors.New("the primary is in no crash loop, or its job runs")

// ErrAnswered is the answer of CrashLoop when a process may have got a position from the
// primary in the last two minutes.
var ErrAnswered = errors.New("the primary gave its position a short time ago, or nobody has asked for long enough")

// waiting is a job that waits for its start, and since when this process sees that.
type waiting struct {
	job   string
	since time.Time
}

// CrashLoop is the last sighting with a position of the primary app, for a failover at now
// from a primary for which CrashLoops is true. A follower that has this position can take
// over. What can get lost is what the primary acknowledged after it and the follower did
// not receive: up to maxAge of the time that the primary ran after it and no process asked,
// and what it took in later runs that were too short for a sample.
//
// No process may have got a position for two minutes, and this one must have asked for that
// long. So a primary that gives one in each of its short runs is failed over only when the
// scheduler waits for over two minutes between them, after about ten restarts. Never is
// one that took writes in a later run and did not say its position, for example because the
// tenants used every connection.
//
// The position has to be from one of the last runs, as many as the scheduler counted, and
// at most maxAge older than the end of that run: a follower can have stopped replicating
// before that. Later runs from before this process asked count too. The controller knows when it ended, so its clock and the one of the process
// must agree within clockSkew.
func (s *Sightings) CrashLoop(app string, jobs []*ct.Job, now time.Time, maxAge time.Duration) (Sighting, error) {
	job := presentJob(jobs)
	if job == nil {
		return Sighting{}, ErrNoCrashLoop
	}
	s.mu.Lock()
	silent := s.silent[app]
	if s.waits[app].job != jobRef(job) {
		if s.waits == nil {
			s.waits = map[string]waiting{}
		}
		s.waits[app] = waiting{job: jobRef(job), since: now}
	}
	waits := now.Sub(s.waits[app].since)
	s.mu.Unlock()
	all, answered, err := s.crashSightings(app, now)
	if err != nil {
		return Sighting{}, err
	}
	if answered || silent.IsZero() || now.Sub(silent) < crashQuiet || waits < crashSettle {
		return Sighting{}, ErrAnswered
	}
	return s.beforeLoop(app, all, endedJobs(jobs, restarts(job)), maxAge)
}

// CrashStopped is CrashLoop once more when the failover has stopped the primary. before
// are its jobs from right before that, and jobs those of now. Its next run can have begun
// in between, and then a process can have a later position.
func (s *Sightings) CrashStopped(app string, before, jobs []*ct.Job, now time.Time, maxAge time.Duration) (Sighting, error) {
	if slices.ContainsFunc(jobs, JobCanRun) {
		return Sighting{}, ErrNoCrashLoop
	}
	all, _, err := s.crashSightings(app, now)
	if err != nil {
		return Sighting{}, err
	}
	return s.beforeLoop(app, all, endedJobs(jobs, restarts(presentJob(before))+1), maxAge)
}

// beforeLoop is what all say of the last of the runs ended that gave a position. ended has
// the last run first.
func (s *Sightings) beforeLoop(app string, all []Sighting, ended []*ct.Job, maxAge time.Duration) (Sighting, error) {
	run := func(job string) int {
		return slices.IndexFunc(ended, func(j *ct.Job) bool { return jobRef(j) == job })
	}
	last, from := Sighting{}, len(ended)
	var unknown time.Time // of the last position of which nobody knows the run
	for _, seen := range all {
		job := seen.positionJob()
		if job == "" && seen.Position != "" && seen.At.After(unknown) {
			unknown = seen.At // The job was not listed as up yet.
		}
		i := run(job)
		if seen.Position == "" || i < 0 || i > from {
			continue
		}
		if seen.Job = job; i < from {
			last, from = seen, i
		} else {
			last = s.latest(last, seen)
		}
	}
	if from == len(ended) || unknown.After(last.At.Add(-clockSkew)) {
		return Sighting{}, ErrNoSighting
	}
	for _, seen := range all {
		if seen.Unsaid && run(seen.Job) < from {
			return Sighting{}, ErrNoSighting
		}
	}
	age := ended[from].UpdatedAt.Sub(last.At)
	if age < -clockSkew || age+s.unwatched(app, ended[:from+1]) > maxAge {
		return Sighting{}, ErrNoSighting
	}
	return last, nil
}

// unwatched is how long the primary app ran before this process began to ask it in vain,
// without the run that ended first. What it wrote in that time nobody knows: perhaps no
// process ran.
func (s *Sightings) unwatched(app string, ended []*ct.Job) (sum time.Duration) {
	s.mu.Lock()
	silent := s.silent[app]
	s.mu.Unlock()
	for i, j := range ended[:len(ended)-1] {
		began, end := *ended[i+1].UpdatedAt, *j.UpdatedAt
		if j.RunAt != nil && j.RunAt.After(began) {
			began = *j.RunAt
		}
		if !silent.IsZero() && silent.Before(end) {
			end = silent
		}
		sum += max(end.Sub(began), 0)
	}
	return sum
}

// crashSightings are the last ones of each process. answered is whether another one may
// have got a position in the last two minutes. It fails when one of them says that the
// primary runs while the controller lists no job of it.
func (s *Sightings) crashSightings(app string, now time.Time) (all []Sighting, answered bool, err error) {
	var records map[string]record
	if s.Store != nil {
		if records, err = s.heardFrom(now); err != nil {
			return nil, false, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	own := s.own[app]
	if own.runsOn() && now.Sub(own.Answered) < lastWord {
		return nil, false, ErrRunsOn
	}
	all = append(all, own.by(now))
	for id, r := range records {
		seen, ok := r.Sightings[app]
		if !ok || id == s.id {
			continue
		}
		a := s.clocks[id].answers[app]
		if seen.runsOn() && now.Sub(a.heard) < lastWord {
			return nil, false, ErrRunsOn
		}
		answered = answered || now.Sub(a.position) < crashQuiet
		all = append(all, seen.shifted(s.clocks[id].shift))
	}
	return all, answered, nil
}

// endedJobs are the n jobs of jobs that ended last, the last one first. There is none when
// a job does not say when it ended.
func endedJobs(jobs []*ct.Job, n int) (ended []*ct.Job) {
	for _, j := range jobs {
		if j == nil || JobCanRun(j) {
			continue
		}
		if j.UpdatedAt == nil {
			return nil
		}
		ended = append(ended, j)
	}
	slices.SortStableFunc(ended, func(a, b *ct.Job) int { return b.UpdatedAt.Compare(*a.UpdatedAt) })
	return ended[:min(len(ended), n)]
}

// positionJob is the job of the run that Position is from, "" when nobody knows it.
func (seen Sighting) positionJob() string {
	if seen.At.Equal(seen.Answered) {
		return seen.Job
	}
	return seen.PositionJob
}
