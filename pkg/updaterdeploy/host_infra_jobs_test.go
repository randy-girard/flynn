package updaterdeploy

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

type fakeInfraHost struct {
	id                   string
	jobs                 map[string]host.ActiveJob
	stopped              []string
	added                []*host.Job
	restartOnce          *host.ActiveJob
	stopErr              error
	stopErrOnce          bool
	stopErrCount         int
	stopErrLeavesRunning bool
	// lagLists is how many ListJobs calls after the first AddJob omit the
	// new job. That is the host still accepting the job.
	lagLists       int
	listedAfterAdd int
	hidden         []*host.Job
	// listErrs are returned, one per call, by ListJobs once a job was
	// added (EDGE-65: the host API stalls while the job starts).
	listErrs []error
	// addErr is what AddJob always answers.
	addErr error
}

func (f *fakeInfraHost) ID() string { return f.id }

func (f *fakeInfraHost) ListJobs() (map[string]host.ActiveJob, error) {
	if len(f.added) > 0 && len(f.listErrs) > 0 {
		err := f.listErrs[0]
		f.listErrs = f.listErrs[1:]
		return nil, err
	}
	if len(f.added) > 0 && f.listedAfterAdd < f.lagLists {
		f.listedAfterAdd++
		return f.jobs, nil
	}
	for _, job := range f.hidden {
		f.jobs[job.ID] = host.ActiveJob{Job: job, Status: host.StatusRunning}
	}
	f.hidden = nil
	return f.jobs, nil
}

func (f *fakeInfraHost) StopJob(id string) error {
	f.stopped = append(f.stopped, id)
	if f.stopErr != nil && (f.stopErrOnce || f.stopErrCount > 0) {
		err := f.stopErr
		if f.stopErrOnce {
			f.stopErr = nil
			f.stopErrOnce = false
			if !f.stopErrLeavesRunning {
				delete(f.jobs, id)
			}
		} else {
			f.stopErrCount--
			if f.stopErrCount == 0 {
				f.stopErr = nil
			}
			if !f.stopErrLeavesRunning && f.stopErrCount == 0 {
				delete(f.jobs, id)
			}
		}
		return err
	}
	j := f.jobs[id]
	j.Status = host.StatusDone
	f.jobs[id] = j
	if f.restartOnce != nil && f.restartOnce.Job != nil {
		r := *f.restartOnce
		f.jobs[r.Job.ID] = r
		f.restartOnce = nil
	}
	return nil
}

func (f *fakeInfraHost) AddJob(job *host.Job) error {
	if f.addErr != nil {
		return f.addErr
	}
	f.added = append(f.added, job)
	if f.lagLists > 0 {
		f.hidden = append(f.hidden, job)
		return nil
	}
	f.jobs[job.ID] = host.ActiveJob{Job: job, Status: host.StatusRunning}
	return nil
}

func (f *fakeInfraHost) GetJob(id string) (*host.ActiveJob, error) {
	j := f.jobs[id]
	return &j, nil
}

func squashArtifact(t *testing.T, layerID string) *ct.Artifact {
	t.Helper()
	m := &ct.ImageManifest{
		Type: ct.ImageManifestTypeV1,
		Rootfs: []*ct.ImageRootfs{{
			Layers: []*ct.ImageLayer{{
				ID:     layerID,
				Type:   ct.ImageLayerTypeSquashfs,
				Length: 10,
			}},
		}},
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return &ct.Artifact{Type: ct.ArtifactTypeFlynn, RawManifest: raw}
}

func TestReplaceHostInfraJobsStopTimeoutThenGoneIsSuccess(t *testing.T) {
	prev := hostInfraStopRetryWait
	hostInfraStopRetryWait = 0
	t.Cleanup(func() { hostInfraStopRetryWait = prev })

	art := squashArtifact(t, "layer-new")
	h := &fakeInfraHost{
		id: "devnode1",
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID: "old",
					Metadata: map[string]string{
						"flynn-controller.app_name": "flannel",
					},
					Config: host.ContainerConfig{
						Env: map[string]string{"FLYNN_JOB_ID": "old"},
					},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
		stopErr:     fmt.Errorf("Delete http://192.168.57.20:1113/host/jobs/old: net/http: timeout awaiting response headers"),
		stopErrOnce: true,
	}
	if err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"flannel": art}, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.stopped) == 0 || h.stopped[0] != "old" {
		t.Fatalf("stopped=%v", h.stopped)
	}
	if len(h.added) != 1 || h.added[0].Mountspecs[0].ID != "layer-new" {
		t.Fatalf("added=%+v", h.added)
	}
}

func TestReplaceHostInfraJobsUnknownErrorWhileRunningRetries(t *testing.T) {
	prev := hostInfraStopRetryWait
	hostInfraStopRetryWait = 0
	t.Cleanup(func() { hostInfraStopRetryWait = prev })

	art := squashArtifact(t, "layer-new")
	h := &fakeInfraHost{
		id: "devnode2",
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID: "old",
					Metadata: map[string]string{
						"flynn-controller.app_name": "discoverd",
					},
					Config: host.ContainerConfig{
						Env: map[string]string{"FLYNN_JOB_ID": "old"},
					},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
		stopErr:              fmt.Errorf("unknown_error: Something went wrong"),
		stopErrOnce:          true,
		stopErrLeavesRunning: true,
	}
	if err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"discoverd": art}, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.stopped) < 2 {
		t.Fatalf("unknown_error while the job is still running must retry, stopped=%v", h.stopped)
	}
}

func TestReplaceHostInfraJobsUnknownErrorRetriesPastThree(t *testing.T) {
	prevWait := hostInfraStopRetryWait
	hostInfraStopRetryWait = 0
	t.Cleanup(func() { hostInfraStopRetryWait = prevWait })

	art := squashArtifact(t, "layer-new")
	h := &fakeInfraHost{
		id: "devnode2",
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID: "old",
					Metadata: map[string]string{
						"flynn-controller.app_name": "discoverd",
					},
					Config: host.ContainerConfig{
						Env: map[string]string{"FLYNN_JOB_ID": "old"},
					},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
		stopErr:              fmt.Errorf("unknown_error: Something went wrong"),
		stopErrCount:         6,
		stopErrLeavesRunning: true,
	}
	if err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"discoverd": art}, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.stopped) < 7 {
		t.Fatalf("discoverd stop must keep retrying a generic 500 while the job is listed, stopped=%d", len(h.stopped))
	}
}

func TestReplaceHostInfraJobsPermanentStopErrorDoesNotRetry(t *testing.T) {
	art := squashArtifact(t, "layer-new")
	h := &fakeInfraHost{
		id: "devnode2",
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID: "old",
					Metadata: map[string]string{
						"flynn-controller.app_name": "discoverd",
					},
					Config:     host.ContainerConfig{Env: map[string]string{"FLYNN_JOB_ID": "old"}},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
		stopErr:              fmt.Errorf("validation_error: job cannot be stopped"),
		stopErrCount:         5,
		stopErrLeavesRunning: true,
	}
	err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"discoverd": art}, nil, false, nil)
	if err == nil {
		t.Fatal("a permanent stop error must fail the update")
	}
	if len(h.stopped) != 1 {
		t.Fatalf("permanent stop errors must not be retried, stopped=%d", len(h.stopped))
	}
}

func TestReplaceHostInfraJobsDedupsDuplicateHostIDs(t *testing.T) {
	art := squashArtifact(t, "layer-new")
	h := &fakeInfraHost{
		id: "devnode1",
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID: "old",
					Metadata: map[string]string{
						"flynn-controller.app_name": "flannel",
					},
					Config: host.ContainerConfig{
						Env: map[string]string{"FLYNN_JOB_ID": "old"},
					},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
	}
	dup := h
	if err := replaceHostInfraJobs([]hostInfraHost{h, dup}, map[string]*ct.Artifact{"flannel": art}, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.stopped) != 1 || len(h.added) != 1 {
		t.Fatalf("duplicate host IDs must replace once, stopped=%v added=%d", h.stopped, len(h.added))
	}
}

func TestReplaceHostInfraDoesNotStartASecondJobWhileTheFirstIsUnlisted(t *testing.T) {
	art := squashArtifact(t, "layer-new")
	h := &fakeInfraHost{
		id:       "devnode2",
		lagLists: 1,
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID: "old",
					Metadata: map[string]string{
						"flynn-controller.app_name": "flannel",
					},
					Config: host.ContainerConfig{
						Env: map[string]string{"FLYNN_JOB_ID": "old"},
					},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
	}
	if err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"flannel": art}, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.added) != 1 {
		t.Fatalf("started %d flannel jobs while the first was still unlisted", len(h.added))
	}
}

func TestReplaceHostInfraJobsSkipsMatchingLayers(t *testing.T) {
	art := squashArtifact(t, "layer-old")
	h := &fakeInfraHost{
		id: "devnode1",
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID: "old",
					Metadata: map[string]string{
						"flynn-controller.app_name": "flannel",
					},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
	}
	if err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"flannel": art}, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.stopped) != 0 || len(h.added) != 0 {
		t.Fatal("matching layers must not restart flannel")
	}
}

func TestReplaceHostInfraJobsRestartsOnNewLayers(t *testing.T) {
	art := squashArtifact(t, "layer-new")
	h := &fakeInfraHost{
		id: "devnode1",
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID: "old",
					Metadata: map[string]string{
						"flynn-controller.app_name": "flannel",
					},
					Config: host.ContainerConfig{
						Env: map[string]string{"FLYNN_JOB_ID": "old"},
					},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
	}
	if err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"flannel": art}, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.stopped) != 1 || h.stopped[0] != "old" {
		t.Fatalf("stopped=%v", h.stopped)
	}
	if len(h.added) != 1 {
		t.Fatalf("added=%d", len(h.added))
	}
	got := h.added[0]
	if got.ID == "old" {
		t.Fatal("replacement must use a new job id")
	}
	if len(got.Mountspecs) != 1 || got.Mountspecs[0].ID != "layer-new" {
		t.Fatalf("mountspecs=%+v", got.Mountspecs)
	}
	if got.Config.Env["FLYNN_JOB_ID"] != got.ID {
		t.Fatal("FLYNN_JOB_ID must match the new job")
	}
}

func TestReplaceHostInfraJobsForceRestartsMatchingLayers(t *testing.T) {
	art := squashArtifact(t, "layer-old")
	h := &fakeInfraHost{
		id: "devnode1",
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID: "old",
					Metadata: map[string]string{
						"flynn-controller.app_name": "discoverd",
					},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
	}
	if err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"discoverd": art}, nil, true, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.stopped) != 1 || len(h.added) != 1 {
		t.Fatal("--force must replace host-infra even when layers match")
	}
}

func TestReplaceHostInfraJobsStopsSchedulerRestartOnOldLayers(t *testing.T) {
	art := squashArtifact(t, "layer-new")
	h := &fakeInfraHost{
		id: "devnode1",
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID: "old",
					Metadata: map[string]string{
						"flynn-controller.app_name": "flannel",
					},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
		restartOnce: &host.ActiveJob{
			Status: host.StatusRunning,
			Job: &host.Job{
				ID: "sched",
				Metadata: map[string]string{
					"flynn-controller.app_name": "flannel",
				},
				Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
			},
		},
	}
	if err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"flannel": art}, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.stopped) < 2 || h.stopped[0] != "old" || h.stopped[1] != "sched" {
		t.Fatalf("stopped=%v want old then scheduler restart", h.stopped)
	}
	if len(h.added) != 1 || h.added[0].Mountspecs[0].ID != "layer-new" {
		t.Fatalf("added=%+v", h.added)
	}
}

func TestReplaceHostInfraJobsAdoptsMatchingLayerJob(t *testing.T) {
	art := squashArtifact(t, "layer-new")
	h := &fakeInfraHost{
		id: "devnode1",
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID: "old",
					Metadata: map[string]string{
						"flynn-controller.app_name": "flannel",
					},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
		restartOnce: &host.ActiveJob{
			Status: host.StatusRunning,
			Job: &host.Job{
				ID: "sched",
				Metadata: map[string]string{
					"flynn-controller.app_name": "flannel",
				},
				Mountspecs: []*host.Mountspec{{ID: "layer-new"}},
			},
		},
	}
	if err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"flannel": art}, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.added) != 0 {
		t.Fatal("matching-layer scheduler job must be adopted, not duplicated")
	}
}

func TestReplaceHostInfraJobsRollsHostsSequentially(t *testing.T) {
	art := squashArtifact(t, "layer-new")
	h1 := &fakeInfraHost{
		id: "n1",
		jobs: map[string]host.ActiveJob{
			"a": {Status: host.StatusRunning, Job: &host.Job{
				ID: "a", Metadata: map[string]string{"flynn-controller.app_name": "flannel"},
				Mountspecs: []*host.Mountspec{{ID: "old"}},
			}},
		},
	}
	h2 := &fakeInfraHost{
		id: "n2",
		jobs: map[string]host.ActiveJob{
			"b": {Status: host.StatusRunning, Job: &host.Job{
				ID: "b", Metadata: map[string]string{"flynn-controller.app_name": "flannel"},
				Mountspecs: []*host.Mountspec{{ID: "old"}},
			}},
		},
	}
	if err := replaceHostInfraJobs([]hostInfraHost{h1, h2}, map[string]*ct.Artifact{"flannel": art}, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if len(h1.added) != 1 || len(h2.added) != 1 {
		t.Fatal("each host must get a replacement")
	}
}

// fakeInfraController records formation changes. With hosts set it acts like
// the scheduler: a formation runs one job per host its tags allow and stops
// its jobs on hosts the tags exclude.
type fakeInfraController struct {
	app        *ct.App
	release    *ct.Release
	releases   []*ct.Release
	artifacts  map[string]*ct.Artifact
	formations map[string]*ct.Formation
	puts       []ct.Formation
	created    []*ct.Release
	hosts      []*fakeInfraHost
}

func newFakeInfraController(t *testing.T, oldLayer string) *fakeInfraController {
	old := squashArtifact(t, oldLayer)
	old.ID = "art-old"
	rel := &ct.Release{ID: "rel-old", ArtifactIDs: []string{"art-old"}}
	return &fakeInfraController{
		app:        &ct.App{ID: "app-flannel", Name: "flannel"},
		release:    rel,
		releases:   []*ct.Release{rel},
		artifacts:  map[string]*ct.Artifact{"art-old": old},
		formations: map[string]*ct.Formation{"rel-old": {AppID: "app-flannel", ReleaseID: "rel-old", Processes: map[string]int{"app": 1}}},
	}
}

func (c *fakeInfraController) GetApp(name string) (*ct.App, error) {
	if name != c.app.Name {
		return nil, controller.ErrNotFound
	}
	return c.app, nil
}
func (c *fakeInfraController) GetAppRelease(string) (*ct.Release, error) { return c.release, nil }
func (c *fakeInfraController) GetArtifact(id string) (*ct.Artifact, error) {
	if a, ok := c.artifacts[id]; ok {
		return a, nil
	}
	return nil, controller.ErrNotFound
}
func (c *fakeInfraController) CreateArtifact(a *ct.Artifact) error {
	c.artifacts[a.ID] = a
	return nil
}
func (c *fakeInfraController) AppReleaseList(string) ([]*ct.Release, error) { return c.releases, nil }
func (c *fakeInfraController) CreateRelease(_ string, r *ct.Release) error {
	r.ID = fmt.Sprintf("rel-new-%d", len(c.created)+1)
	c.created = append(c.created, r)
	c.releases = append(c.releases, r)
	return nil
}
func (c *fakeInfraController) GetFormation(_, releaseID string) (*ct.Formation, error) {
	if f, ok := c.formations[releaseID]; ok {
		return f, nil
	}
	return nil, controller.ErrNotFound
}
func (c *fakeInfraController) SetAppRelease(_, releaseID string) error {
	for _, r := range c.releases {
		if r.ID == releaseID {
			c.release = r
			return nil
		}
	}
	return controller.ErrNotFound
}

func (c *fakeInfraController) PutFormation(f *ct.Formation) error {
	stored := *f
	c.puts = append(c.puts, stored)
	c.formations[f.ReleaseID] = &stored
	var rel *ct.Release
	for _, r := range c.releases {
		if r.ID == f.ReleaseID {
			rel = r
		}
	}
	for _, h := range c.hosts {
		tags := f.Tags["app"]
		allowed := f.Processes["app"] > 0 && ct.HostIDsTagMatches(tags, h.id) && ct.AvoidHostIDsTagMatches(tags, h.id)
		running := false
		for id, j := range h.jobs {
			if j.Status != host.StatusRunning || j.Job.Metadata[hostInfraReleaseKey] != f.ReleaseID {
				continue
			}
			if allowed {
				running = true
			} else {
				j.Status = host.StatusDone
				h.jobs[id] = j
			}
		}
		if allowed && !running && findRunningHostInfraJob(h.jobs, "flannel") == nil {
			id := fmt.Sprintf("%s-sched-%d", h.id, len(c.puts))
			h.jobs[id] = host.ActiveJob{Status: host.StatusRunning, Job: &host.Job{
				ID:         id,
				Metadata:   map[string]string{"flynn-controller.app_name": "flannel", hostInfraReleaseKey: f.ReleaseID},
				Mountspecs: []*host.Mountspec{{ID: jobLayerIDsForArtifact(c.artifacts[rel.ArtifactIDs[0]])}},
			}}
		}
	}
	return nil
}

func jobLayerIDsForArtifact(a *ct.Artifact) string {
	ids := artifactLayerIDs(a)
	if len(ids) != 1 {
		return ""
	}
	return ids[0]
}

func infraJob(id, release, layer string) host.ActiveJob {
	return host.ActiveJob{Status: host.StatusRunning, Job: &host.Job{
		ID:         id,
		Metadata:   map[string]string{"flynn-controller.app_name": "flannel", hostInfraReleaseKey: release},
		Mountspecs: []*host.Mountspec{{ID: layer}},
	}}
}

func newInfraImage(t *testing.T) *ct.Artifact {
	img := squashArtifact(t, "layer-new")
	img.ID = "art-new"
	return img
}

func runHostInfraRollout(t *testing.T, c *fakeInfraController, hosts []hostInfraHost, img *ct.Artifact) {
	t.Helper()
	grace, delay := hostInfraSchedulerGrace, hostInfraFormationRetryDelay
	hostInfraSchedulerGrace, hostInfraFormationRetryDelay = 0, 0
	t.Cleanup(func() { hostInfraSchedulerGrace, hostInfraFormationRetryDelay = grace, delay })
	images := map[string]*ct.Artifact{"flannel": img}
	r, err := prepareHostInfraRollout(c, "flannel", img, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := replaceHostInfraJobs(hosts, images, map[string]*hostInfraRollout{"flannel": r}, false, nil); err != nil {
		t.Fatal(err)
	}
}

func assertHostRunsRelease(t *testing.T, h *fakeInfraHost, release string) {
	t.Helper()
	j := findRunningHostInfraJob(h.jobs, "flannel")
	if j == nil {
		t.Fatalf("%s: no running flannel job", h.id)
	}
	if j.Metadata[hostInfraReleaseKey] != release || jobLayerIDs(j)[0] != "layer-new" {
		t.Fatalf("%s: running release=%s layers=%v, want %s on layer-new", h.id, j.Metadata[hostInfraReleaseKey], jobLayerIDs(j), release)
	}
	running := 0
	for _, a := range h.jobs {
		if a.Status == host.StatusRunning {
			running++
		}
	}
	if running != 1 {
		t.Fatalf("%s: %d running flannel jobs, want 1", h.id, running)
	}
}

// A reboot makes the scheduler restart host-infra jobs from the app's
// release, so the update must leave that release on the pulled image.
func TestReplaceHostInfraJobsMovesAppToPulledImageRelease(t *testing.T) {
	c := newFakeInfraController(t, "layer-old")
	h1 := &fakeInfraHost{id: "n1", jobs: map[string]host.ActiveJob{"a": infraJob("a", "rel-old", "layer-old")}}
	h2 := &fakeInfraHost{id: "n2", jobs: map[string]host.ActiveJob{"b": infraJob("b", "rel-old", "layer-old")}}
	c.hosts = []*fakeInfraHost{h1, h2}

	runHostInfraRollout(t, c, []hostInfraHost{h1, h2}, newInfraImage(t))

	if len(c.created) != 1 || c.created[0].ArtifactIDs[0] != "art-new" {
		t.Fatalf("created=%+v, want one release on art-new", c.created)
	}
	newID := c.created[0].ID
	if c.release.ID != newID {
		t.Fatalf("app release=%s, want %s", c.release.ID, newID)
	}
	if n := c.formations["rel-old"].Processes["app"]; n != 0 {
		t.Fatalf("old formation app=%d, want 0", n)
	}
	if f := c.formations[newID]; f.Processes["app"] != 1 || len(f.Tags) != 0 {
		t.Fatalf("new formation=%+v, want app=1 on every host", f)
	}
	assertHostRunsRelease(t, h1, newID)
	assertHostRunsRelease(t, h2, newID)

	// The new formation is written on no host before any job stops, so a
	// scheduler sync read during the swap lists it (EDGE-116).
	want := []string{
		newID + " staged",
		"rel-old avoid=n1", newID + " hosts=n1",
		"rel-old avoid=n1,n2", newID + " hosts=n1,n2",
		newID + " all", "rel-old zero",
	}
	var got []string
	for _, f := range c.puts {
		tags := f.Tags["app"]
		hostIDs, pinned := tags[ct.FormationHostIDsTag]
		switch {
		case f.Processes["app"] == 0:
			got = append(got, f.ReleaseID+" zero")
		case pinned && hostIDs == "":
			got = append(got, f.ReleaseID+" staged")
		case tags[ct.FormationAvoidHostIDsTag] != "":
			got = append(got, f.ReleaseID+" avoid="+tags[ct.FormationAvoidHostIDsTag])
		case tags[ct.FormationHostIDsTag] != "":
			got = append(got, f.ReleaseID+" hosts="+tags[ct.FormationHostIDsTag])
		default:
			got = append(got, f.ReleaseID+" all")
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("formation changes=%v\nwant %v", got, want)
	}
	if len(h1.added) != 0 || len(h2.added) != 0 {
		t.Fatal("scheduler started the new jobs; the updater must not add duplicates")
	}
}

// A formation left at scale 1 by an earlier update is still active. The next
// rollout only used to zero the app's current release, so the probe kept
// waiting for a second discoverd that never registered.
func TestReplaceHostInfraJobsZerosLeftoverFormations(t *testing.T) {
	c := newFakeInfraController(t, "layer-old")
	stale := &ct.Release{ID: "rel-stale", ArtifactIDs: []string{"art-older"}}
	c.releases = append(c.releases, stale)
	c.formations["rel-stale"] = &ct.Formation{
		AppID: "app-flannel", ReleaseID: "rel-stale", Processes: map[string]int{"app": 1},
	}
	h := &fakeInfraHost{id: "n1", jobs: map[string]host.ActiveJob{"a": infraJob("a", "rel-old", "layer-old")}}
	c.hosts = []*fakeInfraHost{h}

	runHostInfraRollout(t, c, []hostInfraHost{h}, newInfraImage(t))

	if n := c.formations["rel-stale"].Processes["app"]; n != 0 {
		t.Fatalf("leftover formation app=%d, want 0", n)
	}
	if n := c.formations["rel-old"].Processes["app"]; n != 0 {
		t.Fatalf("previous formation app=%d, want 0", n)
	}
	newID := c.created[0].ID
	if f := c.formations[newID]; f.Processes["app"] != 1 {
		t.Fatalf("new formation=%+v, want app=1", f)
	}
}

// Jobs already on the pulled layers but tagged with the old release (left by
// earlier updaters) must still move, or the old release restarts on reboot.
func TestReplaceHostInfraJobsMovesJobOnNewLayersButOldRelease(t *testing.T) {
	c := newFakeInfraController(t, "layer-old")
	h := &fakeInfraHost{id: "n1", jobs: map[string]host.ActiveJob{"a": infraJob("a", "rel-old", "layer-new")}}
	c.hosts = []*fakeInfraHost{h}

	runHostInfraRollout(t, c, []hostInfraHost{h}, newInfraImage(t))

	if len(h.stopped) == 0 || h.stopped[0] != "a" {
		t.Fatalf("stopped=%v, want old-release job a stopped", h.stopped)
	}
	assertHostRunsRelease(t, h, c.created[0].ID)
}

func TestReplaceHostInfraJobsRefusesMissingDataVolume(t *testing.T) {
	c := newFakeInfraController(t, "layer-old")
	dead := infraJob("dead", "rel-old", "layer-old")
	dead.Status = host.StatusFailed
	msg := "job dead required volume gone, but that volume does not exist"
	dead.Error = &msg
	dead.Job.Config.Volumes = []host.VolumeBinding{{Target: "/data", VolumeID: "gone"}}
	h := &fakeInfraHost{
		id:   "n1",
		jobs: map[string]host.ActiveJob{"dead": dead},
	}
	grace, delay := hostInfraSchedulerGrace, hostInfraFormationRetryDelay
	hostInfraSchedulerGrace, hostInfraFormationRetryDelay = 0, 0
	t.Cleanup(func() { hostInfraSchedulerGrace, hostInfraFormationRetryDelay = grace, delay })

	img := newInfraImage(t)
	r, err := prepareHostInfraRollout(c, "flannel", img, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"flannel": img}, map[string]*hostInfraRollout{"flannel": r}, false, nil)
	if err == nil || !volumeMissing(err) {
		t.Fatalf("err=%v, want a missing-volume failure", err)
	}
	if len(h.added) != 0 {
		t.Fatalf("added %d jobs with a missing data volume", len(h.added))
	}
}

func TestReplaceHostInfraJobsIgnoresStaleMissingVolume(t *testing.T) {
	c := newFakeInfraController(t, "layer-old")
	dead := infraJob("dead", "rel-old", "layer-old")
	dead.Status = host.StatusFailed
	msg := "job dead required volume gone, but that volume does not exist"
	dead.Error = &msg
	live := infraJob("live", "rel-old", "layer-old")
	live.Job.Config.Volumes = []host.VolumeBinding{{Target: "/data", VolumeID: "kept"}}
	h := &fakeInfraHost{
		id:   "n1",
		jobs: map[string]host.ActiveJob{"dead": dead, "live": live},
	}

	runHostInfraRollout(t, c, []hostInfraHost{h}, newInfraImage(t))

	if len(h.added) != 1 {
		t.Fatalf("added %d jobs, want the healthy volume reused", len(h.added))
	}
	if got := h.added[0].Config.Volumes; len(got) != 1 || got[0].VolumeID != "kept" {
		t.Fatalf("volumes=%v, want kept", got)
	}
}

// If the scheduler does not start the new job, the updater starts it itself
// under the new release.
func TestReplaceHostInfraJobsStartsNewReleaseJobWithoutScheduler(t *testing.T) {
	c := newFakeInfraController(t, "layer-old")
	h := &fakeInfraHost{id: "n1", jobs: map[string]host.ActiveJob{"a": infraJob("a", "rel-old", "layer-old")}}

	runHostInfraRollout(t, c, []hostInfraHost{h}, newInfraImage(t))

	newID := c.created[0].ID
	if len(h.added) != 1 || h.added[0].Metadata[hostInfraReleaseKey] != newID {
		t.Fatalf("added=%+v, want one job on %s", h.added, newID)
	}
	assertHostRunsRelease(t, h, newID)
}

// An app whose release already carries the pulled image keeps that release.
func TestReplaceHostInfraJobsKeepsReleaseWithPulledImage(t *testing.T) {
	c := newFakeInfraController(t, "layer-new")
	h := &fakeInfraHost{id: "n1", jobs: map[string]host.ActiveJob{"a": infraJob("a", "rel-old", "layer-new")}}
	c.hosts = []*fakeInfraHost{h}

	runHostInfraRollout(t, c, []hostInfraHost{h}, newInfraImage(t))

	if len(c.created) != 0 || len(c.puts) != 0 || len(h.stopped) != 0 {
		t.Fatalf("created=%d puts=%d stopped=%v, want no changes", len(c.created), len(c.puts), h.stopped)
	}
}

// A rerun after an interrupted update reuses the release it created and
// leaves hosts that already moved alone.
func TestReplaceHostInfraJobsResumesInterruptedRollout(t *testing.T) {
	c := newFakeInfraController(t, "layer-old")
	c.artifacts["art-new"] = newInfraImage(t)
	next := &ct.Release{ID: "rel-next", ArtifactIDs: []string{"art-new"}}
	c.releases = append(c.releases, next)
	c.formations["rel-old"].Tags = map[string]map[string]string{"app": {ct.FormationAvoidHostIDsTag: "n1"}}
	c.formations["rel-next"] = &ct.Formation{ReleaseID: "rel-next", Processes: map[string]int{"app": 1},
		Tags: map[string]map[string]string{"app": {ct.FormationHostIDsTag: "n1"}}}
	h1 := &fakeInfraHost{id: "n1", jobs: map[string]host.ActiveJob{"a": infraJob("a", "rel-next", "layer-new")}}
	h2 := &fakeInfraHost{id: "n2", jobs: map[string]host.ActiveJob{"b": infraJob("b", "rel-old", "layer-old")}}
	c.hosts = []*fakeInfraHost{h1, h2}

	runHostInfraRollout(t, c, []hostInfraHost{h1, h2}, newInfraImage(t))

	if len(c.created) != 0 {
		t.Fatalf("created %d releases, want reuse of rel-next", len(c.created))
	}
	if len(h1.stopped) != 0 {
		t.Fatalf("n1 stopped=%v, already on rel-next", h1.stopped)
	}
	if c.release.ID != "rel-next" {
		t.Fatalf("app release=%s, want rel-next", c.release.ID)
	}
	assertHostRunsRelease(t, h1, "rel-next")
	assertHostRunsRelease(t, h2, "rel-next")
}

// stoppingInfraHost marks every added job done at once, the way a scheduler
// holding a stale empty formation stops a fresh job as scale-down.
type stoppingInfraHost struct{ fakeInfraHost }

func (f *stoppingInfraHost) AddJob(job *host.Job) error {
	f.added = append(f.added, job)
	f.jobs[job.ID] = host.ActiveJob{Job: job, Status: host.StatusDone}
	return nil
}

func TestReplaceHostInfraBacksOffWhenStartedJobsAreStoppedAtOnce(t *testing.T) {
	oldTimeout, oldBackoff := hostInfraReplaceTimeout, hostInfraRestartBackoff
	hostInfraReplaceTimeout, hostInfraRestartBackoff = 2*time.Second, 20*time.Millisecond
	defer func() { hostInfraReplaceTimeout, hostInfraRestartBackoff = oldTimeout, oldBackoff }()

	art := squashArtifact(t, "layer-new")
	h := &stoppingInfraHost{fakeInfraHost{
		id: "devnode2",
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID:         "old",
					Metadata:   map[string]string{"flynn-controller.app_name": "flannel"},
					Config:     host.ContainerConfig{Env: map[string]string{"FLYNN_JOB_ID": "old"}},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
	}}
	err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"flannel": art}, nil, false, nil)
	if err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("want an error naming the repeated stops, got %v", err)
	}
	if len(h.added) > hostInfraMaxExternalStops {
		t.Fatalf("started %d flannel jobs that were each stopped at once; want at most %d", len(h.added), hostInfraMaxExternalStops)
	}
}

// EDGE-72's shape per process type: the current formation is not empty
// (another type is scaled), but it runs none of the type an older release
// still runs. Zeroing that release would leave the type with no jobs.
func TestZeroStaleFormationsKeepsAReleaseThatRunsATypeTheCurrentDoesNot(t *testing.T) {
	c := newFakeInfraController(t, "layer-old")
	c.formations["rel-old"].Processes = map[string]int{"app": 0, "web": 1}
	stale := &ct.Release{ID: "rel-stale", ArtifactIDs: []string{"art-older"}}
	c.releases = append(c.releases, stale)
	c.formations["rel-stale"] = &ct.Formation{AppID: "app-flannel", ReleaseID: "rel-stale", Processes: map[string]int{"app": 1}}
	r := &hostInfraRollout{client: c, appID: "app-flannel", oldRelease: c.release, newRelease: c.release}

	if err := r.zeroStaleFormations("rel-old", nil); err != nil {
		t.Fatal(err)
	}
	if n := c.formations["rel-stale"].Processes["app"]; n != 1 {
		t.Fatalf("stale formation app=%d, want 1: the current release runs no app job", n)
	}
}

func flannelHost(id string) *fakeInfraHost {
	return &fakeInfraHost{
		id: id,
		jobs: map[string]host.ActiveJob{
			"old": {
				Status: host.StatusRunning,
				Job: &host.Job{
					ID:         "old",
					Metadata:   map[string]string{"flynn-controller.app_name": "flannel"},
					Config:     host.ContainerConfig{Env: map[string]string{"FLYNN_JOB_ID": "old"}},
					Mountspecs: []*host.Mountspec{{ID: "layer-old"}},
				},
			},
		},
	}
}

// EDGE-65: a ListJobs that times out or is refused while the replacement
// starts is a missed poll, not the end of the update (the old job is
// already stopped at that point, so failing left the host without it).
func TestReplaceHostInfraToleratesTransientListJobsErrors(t *testing.T) {
	art := squashArtifact(t, "layer-new")
	h := flannelHost("devnode2")
	h.listErrs = []error{
		errors.New(`Get "http://192.168.57.21:1113/host/jobs": net/http: timeout awaiting response headers`),
		errors.New(`Get "http://192.168.57.21:1113/host/jobs": dial tcp 192.168.57.21:1113: connect: connection refused`),
	}
	if err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"flannel": art}, nil, false, nil); err != nil {
		t.Fatalf("replacement failed on a transient ListJobs error: %v", err)
	}
	if len(h.listErrs) != 0 {
		t.Fatalf("the injected ListJobs errors were not all hit: %v", h.listErrs)
	}
	if len(h.added) != 1 {
		t.Fatalf("started %d jobs, want 1", len(h.added))
	}
}

func TestReplaceHostInfraListJobsDeadlineNamesTheLastError(t *testing.T) {
	old := hostInfraReplaceTimeout
	hostInfraReplaceTimeout = 300 * time.Millisecond
	defer func() { hostInfraReplaceTimeout = old }()
	art := squashArtifact(t, "layer-new")
	h := flannelHost("devnode2")
	for i := 0; i < 1000; i++ {
		h.listErrs = append(h.listErrs, errors.New("connection refused"))
	}
	err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"flannel": art}, nil, false, nil)
	if err == nil {
		t.Fatal("want an error when ListJobs keeps failing")
	}
	for _, want := range []string{"flannel on devnode2", "list jobs", "last error: connection refused", "after "} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

// CORE-72: the host said why it does not start the job, 90 seconds long.
func TestReplaceHostInfraDeadlineNamesWhyTheJobDoesNotStart(t *testing.T) {
	old := hostInfraReplaceTimeout
	hostInfraReplaceTimeout = 300 * time.Millisecond
	defer func() { hostInfraReplaceTimeout = old }()
	h := flannelHost("devnode2")
	h.addErr = errors.New("volumes_in_use: volume v1 is used by job old")
	err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"flannel": squashArtifact(t, "layer-new")}, nil, false, nil)
	if !errors.Is(err, h.addErr) || !strings.Contains(err.Error(), "flannel on devnode2") {
		t.Fatalf("error %v", err)
	}
}

// A permanent host answer still ends the replacement at once.
func TestReplaceHostInfraFailsFastOnPermanentListJobsError(t *testing.T) {
	art := squashArtifact(t, "layer-new")
	h := flannelHost("devnode2")
	h.listErrs = []error{errors.New("httpclient: raw req: unexpected status 401")}
	start := time.Now()
	if err := replaceHostInfraJobs([]hostInfraHost{h}, map[string]*ct.Artifact{"flannel": art}, nil, false, nil); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v, want the 401", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %s", d)
	}
}

// A stop the host refuses with retry:true (its state database is closing
// for a host update) is retried, as the generic 500 it replaced was
// (CORE-24-F1).
func TestIsTransientHostStopHonoursRetryFlag(t *testing.T) {
	for _, msg := range []string{"state DB closed", "the state database is closing for a host update"} {
		err := httphelper.JSONError{Code: httphelper.ServiceUnavailableErrorCode, Message: msg, Retry: true}
		if !isTransientHostStop(err) {
			t.Errorf("retryable %q is not transient", msg)
		}
		if !isTransientHostStop(fmt.Errorf("stop job: %w", err)) {
			t.Errorf("wrapped retryable %q is not transient", msg)
		}
	}
	if isTransientHostStop(httphelper.JSONError{Code: httphelper.ValidationErrorCode, Message: "bad job"}) {
		t.Error("a validation error is transient")
	}
}
