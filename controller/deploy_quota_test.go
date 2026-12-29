package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/controller/tenancy"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/host/resource"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// quotaApp is an app of an account with a quota. The client of the suite has the key of the
// cluster, like the worker that runs a deployment.
type quotaApp struct {
	s    *S
	c    *C
	app  *ct.App
	rels []*ct.Release
}

func (s *S) quotaApp(c *C, name string, web int) *quotaApp {
	q := &quotaApp{s: s, c: c, app: s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "user:" + name})}
	c.Assert(q.scale(q.release(1), web), IsNil)
	c.Assert(s.api.appRepo.SetRelease(q.app, q.rels[0].ID), IsNil)
	return q
}

func (q *quotaApp) done() {
	for _, rel := range q.rels {
		q.s.c.DeleteFormation(q.app.ID, rel.ID)
	}
	for {
		d, err := q.s.api.deploymentRepo.GetOpen(q.app.ID)
		q.c.Assert(err, IsNil)
		if d == nil {
			return
		}
		q.finish(d)
	}
}

func (q *quotaApp) release(mb int64) *ct.Release {
	web := ct.ProcessType{Resources: resource.Resources{resource.TypeMemory: {Limit: mibPtr(mb)}}}
	rel := q.s.createTestRelease(q.c, q.app.ID, &ct.Release{Processes: map[string]ct.ProcessType{
		"web": web, "worker": oneMiBProcess(), ct.ProcessTypeRelease: {Args: []string{"migrate"}, Resources: web.Resources}}})
	q.rels = append(q.rels, rel)
	return rel
}

func (q *quotaApp) quota(procs, mb int) {
	q.c.Assert(q.s.api.tenancy.SetQuota(&ct.AccountQuota{Account: q.app.OwnerAccount, MaxProcesses: &procs, MaxMemoryMB: &mb}), IsNil)
}

func (q *quotaApp) scale(rel *ct.Release, web int) error {
	return q.s.c.PutFormation(&ct.Formation{AppID: q.app.ID, ReleaseID: rel.ID, Processes: map[string]int{"web": web}})
}

// userScales is a scale request of the owner of the app.
func (q *quotaApp) userScales(rel *ct.Release, web int) error {
	ctx := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{UserID: q.app.OwnerAccount[len("user:"):]})
	err := q.s.api.enforceScale(ctx, q.app, rel, existingProcesses(q.s.api, q.app.ID, rel.ID), map[string]int{"web": web}, nil, false)
	if err == nil {
		q.c.Assert(q.scale(rel, web), IsNil)
	}
	return err
}

func (q *quotaApp) deploy(rel *ct.Release) *ct.Deployment {
	d, err := q.s.c.CreateDeployment(q.app.ID, rel.ID)
	q.c.Assert(err, IsNil)
	q.c.Assert(d.FinishedAt, IsNil)
	return d
}

func (q *quotaApp) finish(d *ct.Deployment) {
	_, err := data.FinishDeployment(q.s.hc.db, d.ID, "complete", "")
	q.c.Assert(err, IsNil)
	q.c.Assert(q.s.api.deploymentRepo.StartNextQueued(q.app.ID), IsNil)
}

const overProcesses, overMemory = ".*max_processes account quota exceeded.*", ".*max_memory_mb account quota exceeded.*"

// The steps of a one-by-one deployment, and then those of an all-at-once one, with a quota that is
// exactly full.
func (s *S) TestADeployFitsAFullQuota(c *C) {
	q := s.quotaApp(c, "deploy-full-quota", 2)
	defer q.done()
	q.quota(2, 2)
	other := q.release(1)
	old, next := q.rels[0], q.release(1)
	c.Assert(q.scale(next, 1), ErrorMatches, overProcesses, Commentf("no deployment runs"))

	d := q.deploy(next)
	for i, step := range []struct {
		rel *ct.Release
		web int
	}{{next, 1}, {old, 1}, {next, 2}, {old, 0}} {
		c.Assert(q.scale(step.rel, step.web), IsNil, Commentf("step %d", i))
	}
	c.Assert(q.scale(next, 3), ErrorMatches, overProcesses, Commentf("more than before"))
	c.Assert(q.scale(other, 1), ErrorMatches, overProcesses, Commentf("a release that is not part of it"))
	// It fails, and the old release comes back.
	c.Assert(q.scale(old, 2), IsNil)
	c.Assert(q.scale(next, 0), IsNil)
	q.finish(d)
	c.Assert(q.scale(next, 1), ErrorMatches, overProcesses, Commentf("the deployment is over"))

	q.deploy(next)
	queued := q.deploy(other)
	c.Assert(queued.Status, Equals, "queued")
	c.Assert(q.scale(next, 2), IsNil)
	c.Assert(q.scale(old, 0), IsNil)
}

func (s *S) TestAnAccountAboveItsQuotaCanDeploy(c *C) {
	q := s.quotaApp(c, "deploy-above-quota", 4)
	defer q.done()
	q.quota(2, 2)
	old, next := q.rels[0], q.release(1)
	q.deploy(next)
	for web := 1; web <= 4; web++ {
		c.Assert(q.scale(next, web), IsNil, Commentf("new %d", web))
		c.Assert(q.scale(old, 4-web), IsNil, Commentf("old %d", 4-web))
	}
	c.Assert(q.scale(next, 5), ErrorMatches, overProcesses)
}

// A deploy that needs more than the quota afterwards does not begin.
func (s *S) TestADeployOverTheQuotaDoesNotBegin(c *C) {
	q := s.quotaApp(c, "deploy-over-quota", 2)
	defer q.done()
	q.quota(2, 3)
	bigger := q.release(2)
	_, err := s.c.CreateDeployment(q.app.ID, bigger.ID)
	c.Assert(err, ErrorMatches, overMemory)
	grpc := make(chan error, 1)
	go func() {
		grpc <- (&grpcAPI{controllerAPI: s.api}).CreateDeployment(&api.CreateDeploymentRequest{Parent: "apps/" + q.app.ID + "/releases/" + bigger.ID}, nil)
	}()
	select {
	case err := <-grpc:
		c.Assert(err, ErrorMatches, overMemory)
	case <-time.After(10 * time.Second):
		c.Fatal("it began")
	}
	list, err := s.c.DeploymentList(q.app.ID)
	c.Assert(err, IsNil)
	c.Assert(list, HasLen, 0)

	q.quota(2, 4)
	q.deploy(bigger)
	// Behind it: its memory counts, not that of the release that still runs.
	c.Assert(q.deploy(q.release(2)).Status, Equals, "queued")
	_, err = s.c.CreateDeployment(q.app.ID, q.release(3).ID)
	c.Assert(err, ErrorMatches, overMemory)
	c.Assert(q.scale(bigger, 2), IsNil)
}

// The room of a deployment is for the deployment. The owner could keep both releases with it.
func (s *S) TestAUserCannotKeepBothReleasesOfADeployment(c *C) {
	q := s.quotaApp(c, "deploy-keep-both", 2)
	defer q.done()
	q.quota(2, 2)
	old, next := q.rels[0], q.release(1)
	q.deploy(next)
	c.Assert(q.userScales(next, 2), ErrorMatches, overProcesses)
	c.Assert(q.scale(next, 1), IsNil)
	c.Assert(q.scale(old, 1), IsNil)
	c.Assert(q.userScales(old, 2), ErrorMatches, overProcesses)
	c.Assert(q.scale(next, 2), IsNil)
	c.Assert(q.userScales(old, 0), IsNil, Commentf("less is always possible"))
	c.Assert(q.userScales(old, 1), ErrorMatches, overProcesses)
	q.quota(3, 3)
	c.Assert(q.userScales(old, 1), IsNil, Commentf("the quota has room for it"))
}

// The deployment still brings its counts to the new release, or back to the old one when it fails.
// What the owner takes away from them meanwhile is no room for a release beside it.
func (s *S) TestAThirdReleaseGetsNoRoomFromADeployment(c *C) {
	q := s.quotaApp(c, "deploy-third-release", 2)
	defer q.done()
	q.quota(2, 2)
	old, next, third := q.rels[0], q.release(1), q.release(1)
	q.deploy(next)
	c.Assert(q.userScales(old, 0), IsNil)
	c.Assert(q.userScales(third, 2), ErrorMatches, overProcesses)
	c.Assert(q.userScales(third, 1), ErrorMatches, overProcesses)
	c.Assert(q.scale(next, 2), IsNil)
	q.quota(3, 3)
	c.Assert(q.userScales(third, 1), IsNil, Commentf("the quota has room for it"))
}

// Only a strategy that takes the new processes away when it fails gets room. The others leave them.
func (s *S) TestAStrategyWithoutARollbackGetsNoRoom(c *C) {
	for _, strategy := range []string{"discoverd-meta", "sirenia"} {
		q := s.quotaApp(c, "deploy-"+strategy, 2)
		q.quota(2, 2)
		next := q.release(1)
		c.Assert(s.c.UpdateApp(&ct.App{ID: q.app.ID, Strategy: strategy}), IsNil)
		q.deploy(next)
		c.Assert(q.scale(next, 1), ErrorMatches, overProcesses, Commentf(strategy))
		q.quota(3, 3)
		c.Assert(q.scale(next, 1), IsNil, Commentf(strategy))
		q.done()
	}
}

// Each failed deploy that leaves processes would add some, when only the ones of now are compared.
func (s *S) TestAReleaseThatAFailedDeployLeft(c *C) {
	q := s.quotaApp(c, "deploy-leftover", 2)
	defer q.done()
	old, left, third := q.rels[0], q.release(1), q.release(1)
	c.Assert(q.scale(left, 1), IsNil)
	q.quota(2, 2)
	_, err := s.c.CreateDeployment(q.app.ID, third.ID)
	c.Assert(err, ErrorMatches, overProcesses+left.ID+".*")
	// This deploy ends with the processes of one release, and so it helps.
	d := q.deploy(left)
	c.Assert(q.scale(left, 2), IsNil)
	c.Assert(q.scale(old, 0), IsNil)
	c.Assert(s.api.appRepo.SetRelease(q.app, left.ID), IsNil)
	q.finish(d)
	q.deploy(third)
}

// The release command runs before anything is moved. When it does not fit, the deploy would fail then.
func (s *S) TestTheReleaseCommandHasToFit(c *C) {
	q := s.quotaApp(c, "deploy-command-fits", 1)
	defer q.done()
	next := s.createTestRelease(c, q.app.ID, &ct.Release{Processes: map[string]ct.ProcessType{"web": oneMiBProcess(),
		ct.ProcessTypeRelease: {Args: []string{"migrate"}, Resources: resource.Resources{resource.TypeMemory: {Limit: mibPtr(2)}}}}})
	q.rels = append(q.rels, next)
	q.quota(1, 1)
	_, err := s.c.CreateDeployment(q.app.ID, next.ID)
	c.Assert(err, ErrorMatches, overMemory+"release command.*")
	// It fits: also when it is larger than what the app has now.
	worker := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{ClusterKey: true})
	for i, quota := range [][2]int{{1, 2}, {1, 100}, {2, 2}} {
		q.quota(quota[0], quota[1])
		d := q.deploy(next)
		job := oneOffJob("app", ct.ProcessTypeRelease, resource.Resources{resource.TypeMemory: {Limit: mibPtr(2)}})
		job.Metadata["flynn-controller.release"] = next.ID
		id := fmt.Sprintf("00000000-0000-4000-8000-00000001290%d", i)
		_, err := s.api.admitOneOff(worker, q.app, job, id)
		c.Assert(err, IsNil, Commentf("quota %v", quota))
		held, err := s.api.accountUsed(q.app.OwnerAccount)
		c.Assert(err, IsNil)
		c.Assert(held.MemoryMB >= 2, Equals, true, Commentf("before it has a row: %+v", held))
		row := &ct.Job{UUID: id, AppID: q.app.ID, ReleaseID: next.ID, Type: "x", State: ct.JobStateUp, Meta: utils.JobMetaFromMetadata(job.Metadata)}
		c.Assert(s.c.PutJob(row), IsNil)
		use, err := s.api.accountUsed(q.app.OwnerAccount)
		c.Assert(err, IsNil)
		c.Assert(use, DeepEquals, &ct.AccountUse{Apps: 1, Processes: 1, MemoryMB: 2}, Commentf("quota %v", quota))
		row.State = ct.JobStateDown
		c.Assert(s.c.PutJob(row), IsNil)
		q.finish(d)
	}
	// It is not run again for a release for which it was run already, or runs now.
	q.quota(1, 1)
	zero := int32(0)
	row := &ct.Job{UUID: "00000000-0000-4000-8000-000000000129", AppID: q.app.ID, ReleaseID: next.ID, Type: ct.ProcessTypeRelease, State: ct.JobStateUp}
	c.Assert(s.c.PutJob(row), IsNil)
	q.finish(q.deploy(next))
	row.State, row.ExitStatus = ct.JobStateDown, &zero
	c.Assert(s.c.PutJob(row), IsNil)
	q.deploy(next)
}

// An app that runs nothing gets its release at once. What the others of the account use is no matter.
func (s *S) TestADeployThatMovesNothing(c *C) {
	q := s.quotaApp(c, "deploy-moves-nothing", 0)
	defer q.done()
	other := s.quotaApp(c, "deploy-moves-nothing-2", 1)
	defer other.done()
	c.Assert(s.hc.db.Exec("UPDATE apps SET owner_account = $2 WHERE app_id = $1", other.app.ID, q.app.OwnerAccount), IsNil)
	c.Assert(s.hc.db.Exec("UPDATE releases SET processes = '{\"web\": {}}' WHERE release_id = $1", other.rels[0].ID), IsNil) // As one of an old Flynn.
	next := q.release(1)
	d, err := s.c.CreateDeployment(q.app.ID, next.ID)
	c.Assert(err, IsNil)
	c.Assert(d.FinishedAt, NotNil)
}

func (s *S) TestADeletedAppUsesNothing(c *C) {
	q := s.quotaApp(c, "deploy-deleted-app", 2)
	defer q.done()
	q.deploy(q.release(1))
	used := func() int {
		use, err := s.api.accountUsed(q.app.OwnerAccount)
		c.Assert(err, IsNil)
		return use.Processes
	}
	c.Assert(q.scale(q.rels[0], 0), IsNil)
	c.Assert(used(), Equals, 2, Commentf("the deployment still has them"))
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", q.app.ID), IsNil)
	c.Assert(used(), Equals, 0)
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = NULL WHERE app_id = $1", q.app.ID), IsNil)
}

// Several deployments wait behind the one that runs. They get no room, and what is counted for the
// last of them is what the one before it leaves.
func (s *S) TestAQueueOfDeployments(c *C) {
	q := s.quotaApp(c, "deploy-queue", 2)
	defer q.done()
	q.quota(2, 2)
	old, next, waits, last := q.rels[0], q.release(1), q.release(1), q.release(1)
	q.deploy(next)
	d := q.deploy(waits)
	c.Assert(d.Status, Equals, "queued")
	c.Assert(q.scale(waits, 1), ErrorMatches, overProcesses, Commentf("it is not its turn"))
	c.Assert(q.scale(next, 2), IsNil)
	c.Assert(q.scale(old, 0), IsNil)
	q.finish(q.deploy(last))
	c.Assert(s.hc.db.Exec(`UPDATE deployments SET processes = '{"web": 3}' WHERE deployment_id = $1`, d.ID), IsNil)
	_, err := s.c.CreateDeployment(q.app.ID, last.ID)
	c.Assert(err, ErrorMatches, overProcesses)
}

// The memory of the two releases of a deployment counts too, and only the cluster key gets the room.
func (s *S) TestTheMemoryAndTheCallerOfAStep(c *C) {
	q := s.quotaApp(c, "deploy-step-memory", 2)
	defer q.done()
	q.quota(10, 4)
	next := q.release(2)
	q.deploy(next)
	c.Assert(q.scale(next, 3), ErrorMatches, overMemory)
	q.quota(2, 4)
	admin := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{UserID: "deploy-step-memory", Scopes: []string{"cluster:admin"}})
	c.Assert(s.api.enforceScale(admin, q.app, next, nil, map[string]int{"web": 1}, nil, false), ErrorMatches, overProcesses)
	c.Assert(q.scale(next, 2), IsNil)
}

// What a deployment ends with is promised to it from its start, and no one else gets it. One that
// waits has no promise: when its turn comes, the account can have given the room away.
func (s *S) TestWhatADeploymentEndsWith(c *C) {
	q := s.quotaApp(c, "deploy-ends-with", 1)
	defer q.done()
	other := s.quotaApp(c, "deploy-ends-with-2", 1)
	defer other.done()
	other.app.OwnerAccount = q.app.OwnerAccount
	c.Assert(s.hc.db.Exec("UPDATE apps SET owner_account = $2 WHERE app_id = $1", other.app.ID, q.app.OwnerAccount), IsNil)
	q.quota(10, 4)
	bigger := q.release(2)
	d := q.deploy(bigger)
	c.Assert(other.scale(other.rels[0], 3), ErrorMatches, overMemory, Commentf("1 of 2 MB for the first app"))
	c.Assert(other.scale(other.rels[0], 2), IsNil)
	use, err := s.api.accountUsed(q.app.OwnerAccount)
	c.Assert(err, IsNil)
	c.Assert(use.MemoryMB, Equals, 4)
	c.Assert(q.scale(bigger, 1), IsNil)
	c.Assert(q.scale(q.rels[0], 0), IsNil)

	c.Assert(other.scale(other.rels[0], 1), IsNil)
	largest := q.release(3)
	c.Assert(q.deploy(largest).Status, Equals, "queued")
	c.Assert(other.scale(other.rels[0], 2), IsNil)
	c.Assert(s.api.appRepo.SetRelease(q.app, bigger.ID), IsNil)
	q.finish(d)
	c.Assert(q.scale(largest, 1), ErrorMatches, overMemory)
}

// Two deployments of an account, with room for what only one of them ends with: the one that started
// first gets it. They do not refuse each other the room.
func (s *S) TestTheFirstOfTwoDeploymentsGetsTheRoom(c *C) {
	a, b := s.quotaApp(c, "deploy-first", 1), s.quotaApp(c, "deploy-first-2", 1)
	defer a.done()
	defer b.done()
	b.app.OwnerAccount = a.app.OwnerAccount
	c.Assert(s.hc.db.Exec("UPDATE apps SET owner_account = $2 WHERE app_id = $1", b.app.ID, a.app.OwnerAccount), IsNil)
	a.quota(10, 4)
	d := a.deploy(a.release(1))
	largeA, largeB := a.release(3), b.release(3)
	c.Assert(a.deploy(largeA).Status, Equals, "queued")
	b.deploy(largeB)
	c.Assert(a.scale(a.rels[1], 1), IsNil)
	c.Assert(a.scale(a.rels[0], 0), IsNil)
	c.Assert(s.api.appRepo.SetRelease(a.app, a.rels[1].ID), IsNil)
	a.finish(d)
	c.Assert(a.scale(largeA, 1), ErrorMatches, overMemory)
	c.Assert(b.scale(largeB, 1), IsNil)
	c.Assert(b.scale(b.rels[0], 0), IsNil)
}

// Jobs that run count for a deploy that needs more than now, and in what the quota says.
func (s *S) TestOneOffsCountForADeploy(c *C) {
	q := s.quotaApp(c, "deploy-one-off-counts", 2)
	defer q.done()
	bigger := q.release(2)
	q.quota(3, 5)
	hold := data.OneOffJob{UUID: "00000000-0000-4000-8000-000000001291", MemoryMB: 2}
	c.Assert(s.api.tenancy.HoldOneOff(q.app.OwnerAccount, hold, time.Minute, func([]data.OneOffJob) error { return nil }), IsNil)
	defer s.api.tenancy.DropOneOffHold(hold.UUID)
	_, err := s.c.CreateDeployment(q.app.ID, bigger.ID)
	c.Assert(err, ErrorMatches, overMemory)
	use, err := s.api.accountUsed(q.app.OwnerAccount)
	c.Assert(err, IsNil)
	c.Assert(use.Processes, Equals, 3)
	c.Assert(use.MemoryMB, Equals, 4)
	q.quota(3, 6)
	q.deploy(bigger)
}

// Another app of the account is not held up, and gets nothing extra.
func (s *S) TestAnotherAppDuringADeployment(c *C) {
	q := s.quotaApp(c, "deploy-other-app", 2)
	defer q.done()
	old, next := q.rels[0], q.release(1)
	other := s.createTestApp(c, &ct.App{Name: "deploy-other-app-2", OwnerAccount: q.app.OwnerAccount})
	rel := s.createTestRelease(c, other.ID, &ct.Release{Processes: map[string]ct.ProcessType{"web": oneMiBProcess()}})
	defer s.c.DeleteFormation(other.ID, rel.ID)
	scaleOther := func(web int) error {
		return s.c.PutFormation(&ct.Formation{AppID: other.ID, ReleaseID: rel.ID, Processes: map[string]int{"web": web}})
	}
	q.quota(3, 3)
	q.deploy(next)
	c.Assert(q.scale(next, 1), IsNil)
	c.Assert(scaleOther(1), IsNil)
	c.Assert(q.scale(old, 1), IsNil)
	c.Assert(scaleOther(2), ErrorMatches, overProcesses, Commentf("1 of 2 is moved, but both count"))
	c.Assert(q.scale(next, 2), IsNil)
}

// A deployment waits for each step as long as the app says. With years it would be room for good.
func (s *S) TestALongDeployTimeoutGetsNoRoom(c *C) {
	q := s.quotaApp(c, "deploy-long-timeout", 2)
	defer q.done()
	q.quota(2, 2)
	next := q.release(1)
	c.Assert(s.c.UpdateApp(&ct.App{ID: q.app.ID, DeployTimeout: data.MaxDeployTimeoutAboveQuota + 1}), IsNil)
	d := q.deploy(next)
	c.Assert(q.scale(next, 1), ErrorMatches, overProcesses)
	q.finish(d)
	c.Assert(s.c.UpdateApp(&ct.App{ID: q.app.ID, DeployTimeout: data.MaxDeployTimeoutAboveQuota}), IsNil)
	q.deploy(next)
	c.Assert(q.scale(next, 1), IsNil)
}

// Every release counts, not only that of the app: else two of them could be scaled up in turn.
func (s *S) TestTheProcessesOfEachReleaseCount(c *C) {
	q := s.quotaApp(c, "quota-each-release", 0)
	defer q.done()
	q.quota(2, 100)
	c.Assert(q.scale(q.release(1), 2), IsNil)
	c.Assert(q.scale(q.rels[0], 1), ErrorMatches, overProcesses)
	c.Assert(q.scale(q.release(1), 1), ErrorMatches, overProcesses)
}

// The scheduler says that a scale is done with the counts that it had.
func (s *S) TestAScaleCompletesAboveTheQuota(c *C) {
	q := s.quotaApp(c, "scale-completes", 4)
	defer q.done()
	q.quota(2, 2)
	procs := map[string]int{"web": 3}
	req := &ct.ScaleRequest{AppID: q.app.ID, ReleaseID: q.rels[0].ID, State: ct.ScaleRequestStatePending, NewProcesses: &procs}
	c.Assert(s.c.PutScaleRequest(req), IsNil)
	req.State = ct.ScaleRequestStateComplete
	c.Assert(s.c.PutScaleRequest(req), IsNil)
	// That changes only the state of the request.
	more := map[string]int{"web": 9}
	req.NewProcesses = &more
	c.Assert(s.c.PutScaleRequest(req), IsNil)
	f, err := s.c.GetFormation(q.app.ID, q.rels[0].ID)
	c.Assert(err, IsNil)
	c.Assert(f.Processes["web"], Equals, 3)
	req.State = ct.ScaleRequestStatePending
	c.Assert(s.c.PutScaleRequest(req), ErrorMatches, overProcesses)
}

func (s *S) TestOneOffsDuringADeployment(c *C) {
	c.Assert(s.api.tenancy.SetSettings(tenancy.ModeSelfHosted, nil), IsNil)
	q := s.quotaApp(c, "deploy-one-offs", 2)
	defer q.done()
	next := q.release(1)
	q.quota(2, 2)
	release, mb := next.ID, int64(1)
	run := func(ctx context.Context, typ string) error {
		job := oneOffJob("app", typ, resource.Resources{resource.TypeMemory: {Limit: mibPtr(mb)}})
		job.Metadata["flynn-controller.release"] = release
		cancel, err := s.api.admitOneOff(ctx, q.app, job, fmt.Sprintf("00000000-0000-4000-8000-%012d", len(typ)))
		if err == nil {
			cancel()
		}
		return err
	}
	worker := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{ClusterKey: true})
	user := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{UserID: "deploy-one-offs"})
	c.Assert(run(worker, ct.ProcessTypeRelease), ErrorMatches, overProcesses, Commentf("no deployment runs"))
	q.deploy(next)
	c.Assert(run(worker, ct.ProcessTypeRelease), IsNil, Commentf("the release command of the deployment"))
	c.Assert(run(user, ct.ProcessTypeRelease), ErrorMatches, overProcesses)
	c.Assert(run(worker, "web"), ErrorMatches, overProcesses)
	release = q.release(1).ID
	c.Assert(run(worker, ct.ProcessTypeRelease), ErrorMatches, overProcesses, Commentf("of another release"))
	release, mb = next.ID, 5
	c.Assert(run(worker, ct.ProcessTypeRelease), ErrorMatches, ".*account quota exceeded.*", Commentf("larger than the app"))
	mb = 1
	// Half of it has moved: the other half is still on its way.
	c.Assert(q.scale(next, 1), IsNil)
	c.Assert(q.scale(q.rels[0], 1), IsNil)
	c.Assert(run(user, "web"), ErrorMatches, overProcesses)
	// The meta of an app is in that of its jobs. An old one can have anything in it.
	q.quota(10, 100)
	job := oneOffJob("app", "web", resource.Resources{resource.TypeMemory: {Limit: mibPtr(1)}})
	job.Metadata[ct.JobMetaAboveQuota] = "x"
	cancel, err := s.api.admitOneOff(user, q.app, job, "00000000-0000-4000-8000-000000001295")
	c.Assert(err, IsNil)
	cancel()
	c.Assert(job.Metadata[ct.JobMetaAboveQuota], Equals, "")
}

// A release command that has the room of its deployment is no process beside the app, until the
// deployment is over. So two apps of an account that is full can deploy at the same time.
func (s *S) TestReleaseCommandsOfTwoApps(c *C) {
	c.Assert(s.api.tenancy.SetSettings(tenancy.ModeSelfHosted, nil), IsNil)
	a, b := s.quotaApp(c, "deploy-commands", 1), s.quotaApp(c, "deploy-commands-2", 1)
	defer a.done()
	defer b.done()
	b.app.OwnerAccount = a.app.OwnerAccount
	c.Assert(s.hc.db.Exec("UPDATE apps SET owner_account = $2 WHERE app_id = $1", b.app.ID, a.app.OwnerAccount), IsNil)
	a.quota(2, 2)
	worker := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{ClusterKey: true})
	used := func() int {
		use, err := s.api.accountUsed(a.app.OwnerAccount)
		c.Assert(err, IsNil)
		return use.Processes
	}
	var deployments []*ct.Deployment
	run := func(q *quotaApp, id string) string {
		next := q.release(1)
		d := q.deploy(next)
		deployments = append(deployments, d)
		job := oneOffJob("app", ct.ProcessTypeRelease, resource.Resources{resource.TypeMemory: {Limit: mibPtr(1)}})
		job.Metadata["flynn-controller.release"] = next.ID
		_, err := s.api.admitOneOff(worker, q.app, job, id)
		c.Assert(err, IsNil)
		c.Assert(s.c.PutJob(&ct.Job{UUID: id, AppID: q.app.ID, ReleaseID: next.ID, Type: ct.ProcessTypeRelease, State: ct.JobStateUp, Meta: utils.JobMetaFromMetadata(job.Metadata)}), IsNil)
		mark := job.Metadata[ct.JobMetaAboveQuota]
		c.Assert(mark == "" || mark == d.ID, Equals, true)
		return mark
	}
	c.Assert(run(a, "00000000-0000-4000-8000-000000001292"), Not(Equals), "")
	c.Assert(used(), Equals, 2)
	c.Assert(run(b, "00000000-0000-4000-8000-000000001293"), Not(Equals), "")
	c.Assert(used(), Equals, 2)
	// A command that goes on after its deployment is a process like any other.
	a.finish(deployments[0])
	c.Assert(used(), Equals, 3)
	b.finish(deployments[1])
	c.Assert(used(), Equals, 4)
	a.quota(5, 5)
	c.Assert(run(a, "00000000-0000-4000-8000-000000001294"), Equals, "", Commentf("the quota has room for it"))
	c.Assert(used(), Equals, 5)
	c.Assert(reservedAppMetaKey(ct.JobMetaAboveQuota), Equals, true)
}

// The quota says how much of it is used, like the checks count it. Billing tells a customer what is
// above it.
func (s *S) TestTheQuotaSaysWhatIsUsed(c *C) {
	q := s.quotaApp(c, "quota-used", 3)
	defer q.done()
	q.quota(2, 2)
	user := s.createLoginUser(c, "quota-used@flynn.test", "quota-used", "pw-quota-used", false).ID
	c.Assert(s.hc.db.Exec("INSERT INTO account_collaborators (account, user_id, role) VALUES ($1, $2, 'deploy')", q.app.OwnerAccount, user), IsNil)
	defer s.hc.db.Exec("DELETE FROM account_collaborators WHERE account = $1", q.app.OwnerAccount)
	billing, err := s.tokenSigner.Sign(&api.AccessToken{UserId: "billing", UserEmail: "billing@flynn.local",
		IssueTime: timestamppb.Now(), ExpireTime: timestamppb.New(time.Now().Add(time.Minute)), Scopes: []string{authz.ScopeAccountQuota}})
	c.Assert(err, IsNil)
	used := func(account string) *ct.AccountUse {
		code, body := s.scopedStatus(c, http.MethodGet, billing, "/accounts/"+account+"/quota", "")
		c.Assert(code, Equals, http.StatusOK, Commentf("%s", body))
		var quota ct.AccountQuota
		c.Assert(json.Unmarshal([]byte(body), &quota), IsNil)
		return quota.Used
	}
	c.Assert(used(q.app.OwnerAccount), DeepEquals, &ct.AccountUse{Apps: 1, Processes: 3, MemoryMB: 3, Collaborators: 1})
	q.deploy(q.release(1))
	c.Assert(q.scale(q.rels[1], 1), IsNil)
	c.Assert(used(q.app.OwnerAccount).Processes, Equals, 3, Commentf("during a deployment"))
	c.Assert(used("user:quota-used-nobody"), DeepEquals, &ct.AccountUse{})
}
