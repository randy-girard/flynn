package main

import (
	"errors"
	"net"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// decommissionedVolumeGrace is how long a decommissioned volume stays on its
// host before the scheduler destroys it. Deleting an app decommissions its
// volumes (NEW-35); so do a redis failover and a review app cleanup. The
// grace covers jobs that are still stopping and leaves an operator a short
// window to copy data off the host.
const decommissionedVolumeGrace = 10 * time.Minute

// reapDecommissionedVolumes destroys, on their hosts, decommissioned volumes
// whose grace period has passed and that no live job holds, then records
// them destroyed. It does the same with scratch volumes (delete_on_stop) that
// no job has: a host destroys them when their job stops, but not when it
// refused the job, or when that destroy failed (DATA-82).
//
// Only the leader does it, and only on healthy hosts. A host that no longer
// has the volume answers 404, which counts as destroyed, so the destroy is
// idempotent. A failed destroy (a busy dataset, a host that went away) is
// retried on the next pass. It runs on the scheduler loop after each volume
// sync.
func (s *Scheduler) reapDecommissionedVolumes(now time.Time) {
	if s.isLeader == nil || !*s.isLeader {
		return
	}
	held := s.volumesHeldByLiveJobs()
	if s.volumeReaping == nil {
		s.volumeReaping = make(map[string]struct{})
	}
	reaps := make(map[string][]*Volume)
	for id, vol := range s.volumes {
		if vol.GetState() == ct.VolumeStateDestroyed || vol.HostID == "" {
			continue
		}
		var unused time.Time
		switch {
		case vol.DecommissionedAt != nil:
			if s.volumeHeldByLiveJob(vol) {
				continue
			}
			unused = *vol.DecommissionedAt
		case vol.DeleteOnStop && vol.GetState() == ct.VolumeStateCreated:
			// JobID does not say that the job uses it: a job that was
			// refused runs with the volume of a later attempt.
			unused = vol.usedAt()
			if unused.Before(vol.seenAt) {
				unused = vol.seenAt
			}
		default:
			continue
		}
		if now.Sub(unused) < decommissionedVolumeGrace {
			continue
		}
		if _, ok := s.volumeReaping[id]; ok {
			continue
		}
		if _, ok := held[id]; ok {
			continue
		}
		h, ok := s.hosts[vol.HostID]
		if !ok || !h.Healthy || h.client == nil {
			continue
		}
		s.volumeReaping[id] = struct{}{}
		reaps[vol.HostID] = append(reaps[vol.HostID], vol)
	}
	for hostID, vols := range reaps {
		h := s.hosts[hostID]
		if !s.loopActive {
			// tests and startup: no loop to hand the result back to
			s.destroyVolumes(h, vols)
			continue
		}
		s.volumeReaps.Add(1)
		go func(h *Host, vols []*Volume) {
			defer s.volumeReaps.Done()
			s.destroyVolumes(h, vols)
		}(h, vols)
	}
}

// destroyVolumes destroys vols on h, except those of a job that runs there. No
// new job gets one of them, so the list of jobs stays good for all.
func (s *Scheduler) destroyVolumes(h *Host, vols []*Volume) {
	log := s.logger.New("fn", "destroyVolumes", "host.id", h.ID)
	used := make(map[string]string)
	jobs, hostErr := h.client.ListActiveJobs()
	if hostErr != nil {
		log.Warn("could not list the jobs of the host, will retry", "volumes", len(vols), "err", hostErr)
	}
	for id, job := range jobs {
		if job.Job == nil {
			continue
		}
		for _, v := range job.Job.Config.Volumes {
			used[v.VolumeID] = id
		}
	}
	for _, vol := range vols {
		vol := vol
		var err error
		var gone bool
		switch {
		case hostErr != nil:
		case used[vol.ID] != "":
			// flynn-host run makes volumes that the scheduler knows no job of
			log.Debug("a job uses the volume", "vol.id", vol.ID, "job.id", used[vol.ID])
		default:
			err = h.client.DestroyVolume(vol.ID)
			gone = err == nil || err == cluster.ErrNotFound || httphelper.IsObjectNotFoundError(err)
			if !gone {
				log.Warn("could not destroy unused volume, will retry", "vol.id", vol.ID, "app.id", vol.AppID, "err", err)
			}
			var netErr net.Error
			if errors.As(err, &netErr) {
				// Do not wait for the timeout of each volume.
				hostErr = err
			}
		}
		s.onLoop(func() {
			delete(s.volumeReaping, vol.ID)
			if !gone {
				return
			}
			msg := "destroyed decommissioned volume"
			if vol.DecommissionedAt == nil {
				msg = "destroyed leftover scratch volume"
			}
			log.Info(msg, "vol.id", vol.ID, "app.id", vol.AppID, "job.type", vol.JobType, "decommissioned_at", vol.DecommissionedAt, "already_gone", err != nil)
			vol.SetState(ct.VolumeStateDestroyed)
			vol.JobID = nil
			s.persistVolume(vol)
		})
	}
}

// volumesHeldByLiveJobs returns the IDs of volumes a job that has not
// stopped lists, so a volume whose JobID was cleared but that a pending or
// running job still names is not destroyed under it.
func (s *Scheduler) volumesHeldByLiveJobs() map[string]struct{} {
	out := make(map[string]struct{})
	for _, job := range s.jobs {
		if job == nil || job.State == JobStateStopped {
			continue
		}
		for _, v := range job.Volumes {
			if v != nil {
				out[v.ID] = struct{}{}
			}
		}
	}
	return out
}
