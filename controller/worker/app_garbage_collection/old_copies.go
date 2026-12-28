package app_garbage_collection

import (
	"encoding/json"
	"errors"

	"github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/cluster"
	sireniaclient "github.com/randy-girard/flynn/pkg/sirenia/client"
	"github.com/randy-girard/flynn/pkg/sirenia/state"
)

// errCopiesNotReady makes que run the job again, each time after a longer wait.
var errCopiesNotReady = errors.New("not every copy of the database is known to be in sync")

// oldCopiesTries is how often. The last time is about two and a half hours after the deploy.
// Then the next deploy uses the old volumes, or a later run releases them.
const oldCopiesTries = 8

// clusterState is what the peers of a service publish, nil when there is nothing. Tests replace
// it and peerStatus.
var clusterState = func(service string) (*state.State, error) {
	meta, err := discoverd.NewService(service).GetMeta()
	if discoverd.IsNotFound(err) || err == nil && len(meta.Data) == 0 {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	s := &state.State{}
	return s, json.Unmarshal(meta.Data, s)
}

var peerStatus = func(addr string) (*sireniaclient.Status, error) {
	return sireniaclient.NewClient(addr).Status()
}

// releaseOldCopies releases the volumes that a deploy of the platform Postgres leaves
// (CORE-106). A new peer starts beside the old one, so it needs a volume of its own, and nobody
// used the old one again before the next deploy: each host kept a second copy.
//
// The old volumes are the only way back until the new copies are good. So it needs every peer
// that the formation asks for, on the current release, with a known volume, and each standby has
// what the primary has. The scheduler destroys the volumes after its grace, and none that a job
// has.
//
// Only volumes from before the last deploy go. A younger one is not from a deploy: after a
// restore of the platform on the same hosts it can have newer data than the database.
//
// The database of a user can be a system app with sirenia too (MongoDB). It must not get the key
// of the cluster, which peerStatus sends.
func (c *context) releaseOldCopies(app *ct.App) error {
	if !ct.SystemAppMeta(app.Meta) || app.Name != "postgres" {
		return nil
	}
	release, err := c.client.GetAppRelease(app.ID)
	if err == controller.ErrNotFound {
		return nil
	} else if err != nil {
		return err
	}
	typ := release.Env["SIRENIA_PROCESS"]
	service := release.Processes[typ].Service
	if typ == "" || service == "" || release.Env["SINGLETON"] == "true" {
		return nil
	}
	formation, err := c.client.GetFormation(app.ID, release.ID)
	if err == controller.ErrNotFound {
		return nil
	} else if err != nil {
		return err
	}
	peers := formation.Processes[typ]
	list, err := c.client.AppVolumeList(app.ID)
	if err != nil {
		return err
	}
	var volumes []*ct.Volume
	for _, vol := range list {
		if vol.JobType == typ && vol.State == ct.VolumeStateCreated && vol.DecommissionedAt == nil && !vol.DeleteOnStop {
			volumes = append(volumes, vol)
		}
	}
	if peers < 2 || len(volumes) <= peers {
		return nil
	}

	deploys, err := c.client.DeploymentList(app.ID)
	if err != nil {
		return err
	}
	if len(deploys) == 0 || deploys[0].CreatedAt == nil {
		return nil
	}
	if deploys[0].FinishedAt == nil {
		return errCopiesNotReady // its peers can get the old volumes
	}

	s, err := clusterState(service)
	if err != nil {
		return err
	}
	jobs := jobsInSync(s, release.ID, sireniaclient.ProcessIDKey(typ))
	if len(jobs) != peers {
		return errCopiesNotReady
	}
	appJobs, err := c.client.JobList(app.ID)
	if err != nil {
		return err
	}
	for _, job := range appJobs {
		if job.Type == typ && !job.IsDown() && !jobs[job.UUID] {
			return errCopiesNotReady // the next deploy, perhaps, and it can have one of the volumes
		}
	}
	var old []*ct.Volume
	used := 0
	for _, vol := range volumes {
		if vol.JobID != nil && jobs[*vol.JobID] {
			used++
		} else if vol.CreatedAt != nil && vol.CreatedAt.Before(*deploys[0].CreatedAt) {
			old = append(old, vol)
		}
	}
	if used != peers {
		return errCopiesNotReady
	}
	for _, vol := range old {
		ok, err := c.releaseVolume(app.ID, vol)
		if err != nil {
			return err
		}
		if !ok {
			return errCopiesNotReady // another job has it by now
		}
		c.logger.Info("released a volume that an earlier deploy left", "app.id", app.ID, "vol.id", vol.ID, "host.id", vol.HostID)
	}
	return nil
}

// jobsInSync is the jobs of the peers when all of them run from the release and each standby
// follows the one before it and has what the primary has. Otherwise it is nil.
func jobsInSync(s *state.State, releaseID, idKey string) map[string]bool {
	if s == nil || s.Primary == nil {
		return nil
	}
	primary, err := peerStatus(s.Primary.Addr)
	if err != nil || primary.Database == nil || !primary.Database.ReadWrite {
		return nil
	}
	up := primary
	jobs := make(map[string]bool)
	for _, inst := range append([]*discoverd.Instance{s.Primary, s.Sync}, s.Async...) {
		if inst == nil || inst.Meta["FLYNN_RELEASE_ID"] != releaseID {
			return nil
		}
		id, err := cluster.ExtractUUID(inst.Meta["FLYNN_JOB_ID"])
		if err != nil {
			return nil
		}
		if inst != s.Primary {
			down, err := peerStatus(inst.Addr)
			if err != nil || !sireniaclient.CaughtUp(primary, down) || !sireniaclient.ReplSynced(up, down, inst, idKey) {
				return nil
			}
			up = down
		}
		jobs[id] = true
	}
	return jobs
}
