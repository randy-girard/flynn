package app_garbage_collection

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/inconshreveable/log15"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	sireniaclient "github.com/randy-girard/flynn/pkg/sirenia/client"
	"github.com/randy-girard/flynn/pkg/sirenia/state"
)

// copiesCluster is the platform Postgres after a deploy: three peers on new volumes, and the
// three volumes that the old ones had.
type copiesCluster struct {
	controller.Client
	app       *ct.App
	release   *ct.Release
	formation *ct.Formation
	volumes   []*ct.Volume
	jobs      []*ct.Job
	state     *state.State
	status    map[string]*sireniaclient.Status // by address
	gone      []string
}

func (c *copiesCluster) GetAppRelease(string) (*ct.Release, error)       { return c.release, nil }
func (c *copiesCluster) GetFormation(_, _ string) (*ct.Formation, error) { return c.formation, nil }
func (c *copiesCluster) AppVolumeList(string) ([]*ct.Volume, error)      { return c.volumes, nil }
func (c *copiesCluster) JobList(string) ([]*ct.Job, error)               { return c.jobs, nil }
func (c *copiesCluster) DecommissionVolume(_ string, vol *ct.Volume) error {
	c.gone = append(c.gone, vol.ID)
	return nil
}

func newCopiesCluster(t *testing.T) *copiesCluster {
	c := &copiesCluster{
		app: &ct.App{ID: "postgres", Name: "postgres", Meta: map[string]string{"flynn-system-app": "true"}},
		release: &ct.Release{ID: "new", Env: map[string]string{"SIRENIA_PROCESS": "postgres"}, Processes: map[string]ct.ProcessType{
			"postgres": {Service: "postgres", Volumes: []ct.VolumeReq{{Path: "/data"}}}, "web": {},
		}},
		formation: &ct.Formation{Processes: map[string]int{"postgres": 3, "web": 2}},
		state:     &state.State{},
		status:    map[string]*sireniaclient.Status{},
	}
	for i, n := range []string{"1", "2", "3"} {
		id := "job" + n
		inst := &discoverd.Instance{Addr: "192.0.2." + n + ":5432", Meta: map[string]string{"FLYNN_JOB_ID": "node" + n + "-" + id, "FLYNN_RELEASE_ID": "new"}}
		switch i {
		case 0:
			c.state.Primary = inst
		case 1:
			c.state.Sync = inst
		default:
			c.state.Async = append(c.state.Async, inst)
		}
		c.status[inst.Addr] = &sireniaclient.Status{Database: &sireniaclient.DatabaseInfo{Running: true, ReadWrite: i == 0, XLog: "0/5000000"}}
		c.jobs = append(c.jobs, &ct.Job{ID: "node" + n + "-" + id, UUID: id, Type: "postgres", ReleaseID: "new", State: ct.JobStateUp})
		stopped := "old" + n
		c.volumes = append(c.volumes,
			&ct.Volume{ID: "new" + n, HostID: "node" + n, JobType: "postgres", State: ct.VolumeStateCreated, JobID: &id},
			&ct.Volume{ID: "old" + n, HostID: "node" + n, JobType: "postgres", State: ct.VolumeStateCreated, JobID: &stopped})
	}
	c.volumes[1].JobID = nil
	c.jobs = append(c.jobs, &ct.Job{UUID: "old2", Type: "postgres", ReleaseID: "old", State: ct.JobStateDown}, &ct.Job{UUID: "web1", Type: "web", ReleaseID: "new", State: ct.JobStateUp})
	oldState, oldStatus := clusterState, peerStatus
	t.Cleanup(func() { clusterState, peerStatus = oldState, oldStatus })
	clusterState = func(service string) (*state.State, error) {
		if service != "postgres" {
			t.Fatalf("asked for the state of %q", service)
		}
		return c.state, nil
	}
	peerStatus = func(addr string) (*sireniaclient.Status, error) {
		if st := c.status[addr]; st != nil {
			return st, nil
		}
		return nil, errors.New("no answer")
	}
	return c
}

func (c *copiesCluster) release1() error {
	return (&context{client: c, logger: log15.New()}).releaseOldCopies(c.app)
}

func TestOldCopiesGoOnceTheNewOnesAreInSync(t *testing.T) {
	c := newCopiesCluster(t)
	if err := c.release1(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(c.gone)
	if got := strings.Join(c.gone, " "); got != "old1 old2 old3" {
		t.Fatalf("decommissioned %q", got)
	}
}

func TestOldCopiesStay(t *testing.T) {
	standby := "192.0.2.3:5432"
	for what, tc := range map[string]struct {
		change func(*copiesCluster)
		again  bool // the job has to look again
	}{
		"a standby makes its base backup":   {func(c *copiesCluster) { c.status[standby].Database.Running = false }, true},
		"a standby is behind":               {func(c *copiesCluster) { c.status[standby].Database.XLog = "0/1000000" }, true},
		"a standby has stalled":             {func(c *copiesCluster) { c.status[standby].Database.StandbyStalled = true }, true},
		"a standby does not answer":         {func(c *copiesCluster) { delete(c.status, standby) }, true},
		"the primary takes no writes":       {func(c *copiesCluster) { c.status["192.0.2.1:5432"].Database.ReadWrite = false }, true},
		"a peer is missing":                 {func(c *copiesCluster) { c.state.Async = nil }, true},
		"no state":                          {func(c *copiesCluster) { c.state = nil }, true},
		"a peer of the old release":         {func(c *copiesCluster) { c.state.Sync.Meta["FLYNN_RELEASE_ID"] = "old" }, true},
		"the volume of a peer is not known": {func(c *copiesCluster) { c.volumes[4].JobID = nil }, true},
		"another peer starts": {func(c *copiesCluster) {
			c.jobs = append(c.jobs, &ct.Job{UUID: "job4", Type: "postgres", ReleaseID: "next", State: ct.JobStatePending})
		}, true},
		"one peer only":          {func(c *copiesCluster) { c.formation.Processes["postgres"] = 1 }, false},
		"a singleton":            {func(c *copiesCluster) { c.release.Env["SINGLETON"] = "true" }, false},
		"an app of a user":       {func(c *copiesCluster) { c.app.Meta = nil }, false},
		"an app without sirenia": {func(c *copiesCluster) { delete(c.release.Env, "SIRENIA_PROCESS") }, false},
		"no old volume, and a standby is away": {func(c *copiesCluster) {
			c.volumes = []*ct.Volume{c.volumes[0], c.volumes[2], c.volumes[4]}
			delete(c.status, standby)
		}, false},
	} {
		t.Run(what, func(t *testing.T) {
			c := newCopiesCluster(t)
			tc.change(c)
			if err := c.release1(); errors.Is(err, errCopiesNotReady) != tc.again || err != nil && !tc.again {
				t.Errorf("err = %v, again = %v", err, tc.again)
			}
			if len(c.gone) > 0 {
				t.Errorf("decommissioned %q", c.gone)
			}
		})
	}
}

// What is no copy of the database, or is gone already, stays as it is.
func TestOldCopiesLeavesOtherVolumes(t *testing.T) {
	c := newCopiesCluster(t)
	c.volumes[1].JobType = "web"
	c.volumes[3].DeleteOnStop = true
	c.volumes[5].State = ct.VolumeStateDestroyed
	if err := c.release1(); err != nil || len(c.gone) > 0 {
		t.Fatalf("err %v, decommissioned %q", err, c.gone)
	}
}
