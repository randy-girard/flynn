package app_garbage_collection

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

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
	deploys   []*ct.Deployment                 // the newest one first
	taken     bool                             // the volumes have another job by now
	gone      []string
}

func (c *copiesCluster) GetAppRelease(string) (*ct.Release, error)       { return c.release, nil }
func (c *copiesCluster) GetFormation(_, _ string) (*ct.Formation, error) { return c.formation, nil }
func (c *copiesCluster) AppVolumeList(string) ([]*ct.Volume, error)      { return c.volumes, nil }
func (c *copiesCluster) JobList(string) ([]*ct.Job, error)               { return c.jobs, nil }
func (c *copiesCluster) DeploymentList(string) ([]*ct.Deployment, error) { return c.deploys, nil }

func (c *copiesCluster) releaseVolume(_ string, vol *ct.Volume) (bool, error) {
	if c.taken {
		return false, nil
	}
	c.gone = append(c.gone, vol.ID)
	return true, nil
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
	at := func(hours int) *time.Time { t := time.Now().Add(time.Duration(hours) * time.Hour); return &t }
	c.deploys = []*ct.Deployment{
		{ID: "d2", NewReleaseID: "new", Status: "complete", CreatedAt: at(-2), FinishedAt: at(-1)},
		{ID: "d1", NewReleaseID: "old", Status: "complete", CreatedAt: at(-9), FinishedAt: at(-8)},
	}
	var up *discoverd.Instance
	for i, n := range []string{"1", "2", "3"} {
		id := "job" + n
		inst := &discoverd.Instance{Addr: "192.0.2." + n + ":5432", Meta: map[string]string{"FLYNN_JOB_ID": "node" + n + "-" + id, "FLYNN_RELEASE_ID": "new", "POSTGRES_ID": id}}
		switch i {
		case 0:
			c.state.Primary = inst
		case 1:
			c.state.Sync = inst
		default:
			c.state.Async = append(c.state.Async, inst)
		}
		db := &sireniaclient.DatabaseInfo{Running: true, ReadWrite: i == 0, XLog: "0/5000000", Config: &state.Config{Upstream: up}}
		if up != nil {
			c.status[up.Addr].Database.SyncedDownstream = inst
		}
		c.status[inst.Addr] = &sireniaclient.Status{Peer: &state.PeerInfo{ID: id}, Database: db}
		up = inst
		c.jobs = append(c.jobs, &ct.Job{ID: "node" + n + "-" + id, UUID: id, Type: "postgres", ReleaseID: "new", State: ct.JobStateUp})
		stopped := "old" + n
		c.volumes = append(c.volumes,
			&ct.Volume{ID: "new" + n, HostID: "node" + n, JobType: "postgres", State: ct.VolumeStateCreated, JobID: &id, CreatedAt: at(-2)},
			&ct.Volume{ID: "old" + n, HostID: "node" + n, JobType: "postgres", State: ct.VolumeStateCreated, JobID: &stopped, CreatedAt: at(-9)})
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
	return (&context{client: c, logger: log15.New(), releaseVolume: c.releaseVolume}).releaseOldCopies(c.app)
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
		"the next deploy has begun": {func(c *copiesCluster) {
			c.deploys = append([]*ct.Deployment{{ID: "d3", NewReleaseID: "next", Status: "pending", CreatedAt: c.deploys[0].FinishedAt}}, c.deploys...)
		}, true},
		"a volume has another job by now": {func(c *copiesCluster) { c.taken = true }, true},
		"a standby is ahead of the primary": {func(c *copiesCluster) {
			c.status["192.0.2.2:5432"].Database.SyncedDownstream = nil
			c.status[standby].Database.XLog = "0/5000100"
		}, true},
		"a standby follows another peer": {func(c *copiesCluster) {
			c.status[standby].Database.Config.Upstream = c.state.Primary
		}, true},
		"a database of a user":   {func(c *copiesCluster) { c.app.Name = "mongodb-1f0c" }, false},
		"no deploy yet":          {func(c *copiesCluster) { c.deploys = nil }, false},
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

	// After a restore of the platform the volumes from before it can have newer data. They are
	// not older than the last deploy, so they stay until the next one.
	c = newCopiesCluster(t)
	for _, vol := range c.volumes {
		vol.CreatedAt = c.deploys[0].FinishedAt
	}
	c.volumes[1].CreatedAt = c.deploys[1].CreatedAt
	if err := c.release1(); err != nil || strings.Join(c.gone, " ") != "old1" {
		t.Fatalf("err %v, decommissioned %q", err, c.gone)
	}
}

// Every database of a user has its own key, and the key of the cluster is for none of them.
func TestOldCopiesAsksOnlyThePlatformPostgres(t *testing.T) {
	c := newCopiesCluster(t)
	c.app.Name, c.release.Env["APPLIANCE_KEY"] = "mongodb-1f0c", "key"
	clusterState = func(service string) (*state.State, error) {
		t.Errorf("asked for the state of %q", service)
		return nil, errors.New("not now")
	}
	peerStatus = func(addr string) (*sireniaclient.Status, error) {
		t.Errorf("sent the key of the cluster to %s", addr)
		return nil, errors.New("not now")
	}
	if err := c.release1(); err != nil {
		t.Error(err)
	}
}

func TestReleaseOldCopiesAgain(t *testing.T) {
	c := newCopiesCluster(t)
	ctx := &context{client: c, logger: log15.New(), releaseVolume: c.releaseVolume}
	c.taken = true
	for _, count := range []int32{0, oldCopiesTries - 1} {
		if again, err := ctx.tryReleaseOldCopies(c.app, count, ctx.logger); !again || err != nil {
			t.Errorf("after %d errors: again %v, %v", count, again, err)
		}
	}
	if again, err := ctx.tryReleaseOldCopies(c.app, oldCopiesTries, ctx.logger); again || err != nil {
		t.Errorf("at the end: again %v, %v", again, err)
	}
	ctx.releaseVolume = func(string, *ct.Volume) (bool, error) { return false, errors.New("no database") }
	if again, err := ctx.tryReleaseOldCopies(c.app, 0, ctx.logger); again || err == nil {
		t.Errorf("a failure: again %v, %v", again, err)
	}
	c.taken, ctx.releaseVolume = false, c.releaseVolume
	if again, err := ctx.tryReleaseOldCopies(c.app, 0, ctx.logger); again || err != nil || len(c.gone) != 3 {
		t.Errorf("done: again %v, %v, released %q", again, err, c.gone)
	}
}
