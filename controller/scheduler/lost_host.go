package main

import (
	"errors"
	"net"
	"syscall"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
)

// silentHostChecks is how many checks in a row must find a machine silent, so that a
// scheduler that was stopped itself does not take that time for an outage.
const silentHostChecks = 3

var errHostSilent = errors.New("the machine of the host does not answer")

// hostAnswers reports whether the machine of h is on and can be reached. It refuses a
// connection at once when flynn-host does not run.
func hostAnswers(h utils.HostClient) bool {
	conn, err := net.DialTimeout("tcp", h.Addr(), hostDialTimeout)
	if err == nil {
		conn.Close()
	}
	return answered(err)
}

func answered(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return false
	}
	return !errors.Is(err, syscall.EHOSTUNREACH) && !errors.Is(err, syscall.EHOSTDOWN) && !errors.Is(err, syscall.ENETUNREACH)
}

// lookAtHost runs off the scheduler loop. GetStatus of a host that is off takes 10 s.
func (s *Scheduler) lookAtHost(id string, h utils.HostClient) hostCheckResult {
	if !s.hostAnswers(h) {
		return hostCheckResult{id: id, err: errHostSilent, silent: true}
	}
	_, err := h.GetStatus()
	return hostCheckResult{id: id, err: err}
}

// checkHost applies a look at an unhealthy host and reports whether it needs another one.
//
// When the machine is silent, jobs without data are replaced early. All others wait until the
// host is given up: a host that only cannot be reached may still run its database, and what a
// failover does then must not come too soon.
func (s *Scheduler) checkHost(h *Host, res hostCheckResult, now time.Time) bool {
	log := s.logger.New("fn", "checkHost", "host.id", h.ID)
	if res.err == nil {
		log.Info("host is now healthy")
		h.Healthy = true
		h.Checks = 0
		h.awaySince, h.silentSince, h.silentChecks = time.Time{}, time.Time{}, 0
		s.triggerSyncJobs() // jobs that were replaced may still run there
		return false
	}
	h.Checks++
	if h.awaySince.IsZero() {
		h.awaySince = now
	}
	if !res.silent {
		h.silentSince, h.silentChecks = time.Time{}, 0
	} else if h.silentChecks++; h.silentChecks == 1 {
		h.silentSince = now
	}
	if away := now.Sub(h.awaySince); away >= s.hostAwayTimeout {
		log.Warn("host does not answer, unfollowing", "checks", h.Checks, "duration", away, "err", res.err)
		s.unfollowHost(h)
		return false
	}
	if h.silentChecks >= silentHostChecks && now.Sub(h.silentSince) >= s.hostSilentTimeout {
		s.replaceJobsOf(h, now)
	}
	return true
}

// replaceJobsOf counts the jobs of h that keep no data as stopped, so that others take
// their place.
func (s *Scheduler) replaceJobsOf(h *Host, now time.Time) {
	s.noteGivenUp(h, now)
	for _, job := range s.jobs {
		if job.HostID == h.ID && job.IsRunning() && job.keepsNoData() {
			s.logger.Warn("replacing the job of a host whose machine is silent", "fn", "replaceJobsOf", "host.id", h.ID, "job.id", job.JobID)
			s.markAsStopped(job)
		}
	}
}

// keepsNoData reports whether another job on any host can take the place of j at once.
func (j *Job) keepsNoData() bool {
	proc, ok := j.processType()
	if !ok || proc.Omni || ct.IsBuilderProcessType(j.Type) {
		return false
	}
	for _, r := range j.VolumeRequests() {
		if !r.DeleteOnStop {
			return false
		}
	}
	return true
}

// noteGivenUp remembers when the jobs of h count as stopped although nobody saw them stop.
func (s *Scheduler) noteGivenUp(h *Host, now time.Time) {
	if s.hostGivenUp == nil {
		s.hostGivenUp = make(map[string]time.Time)
	}
	s.hostGivenUp[h.ID] = now
}

// tookThePlaceOf reports whether job serves instead of back, a job that cameBack. While it
// starts and no router has it, neither of them serves. A job from long after the outage has
// nothing to do with it: then the last one stops, as at any scale-down.
func (s *Scheduler) tookThePlaceOf(job, back *Job) bool {
	if h := s.hosts[job.HostID]; h == nil || !h.Healthy {
		return false // its host is lost now
	}
	return (job.State == JobStateRunning || s.routerBackends[job.JobID] != nil) &&
		job.StartedAt.Before(s.hostGivenUp[back.HostID].Add(5*time.Minute))
}

// cameBack reports whether job ran on while its host was given up, and no router has it.
// Discoverd dropped it meanwhile, so nobody finds it until it registers again, which can take
// 10 s. The scheduler has forgotten the job itself, so only its host and age tell.
func (s *Scheduler) cameBack(job *Job) bool {
	at, ok := s.hostGivenUp[job.HostID]
	return ok && job.StartedAt.Before(at) && s.routerBackends[job.JobID] == nil && job.keepsNoData()
}
