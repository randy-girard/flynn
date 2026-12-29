package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
	host "github.com/randy-girard/flynn/host/types"
)

// accountUse is how many processes run for an account, and with how much memory.
type accountUse struct {
	procs int
	memMB int64
}

func (u accountUse) plus(o accountUse) (accountUse, error) {
	mem, err := addMemoryMB(u.memMB, o.memMB)
	return accountUse{u.procs + o.procs, mem}, err
}

func (u accountUse) within(o accountUse) bool {
	return u.procs <= o.procs && u.memMB <= o.memMB
}

func isClusterKey(ctx context.Context) bool {
	tok := authz.TokenFromContext(ctx)
	return tok != nil && tok.ClusterKey
}

func partOfDeployment(moves []data.OpenDeployment, appID, releaseID string) bool {
	for _, d := range moves {
		if d.AppID == appID && (d.OldRelease == releaseID || d.NewRelease == releaseID) {
			return true
		}
	}
	return false
}

func withoutApp(moves []data.OpenDeployment, appID string) []data.OpenDeployment {
	var out []data.OpenDeployment
	for _, d := range moves {
		if d.AppID != appID {
			out = append(out, d)
		}
	}
	return out
}

// deployFormation is release with counts, without the types that it does not have: a deployment
// skips those.
func deployFormation(app *ct.App, releaseID string, types map[string]ct.ProcessType, counts map[string]int, tags map[string]map[string]string) memoryFormation {
	f := memoryFormation{Owner: app.OwnerAccount, AppID: app.ID, ReleaseID: releaseID, Processes: map[string]int{}, Tags: tags, Types: types}
	for typ, n := range ct.WithoutReleaseProcessCounts(counts) {
		if _, ok := types[typ]; ok {
			f.Processes[typ] = n
		}
	}
	return f
}

// withoutEnd is moves without what the deployment of the app ends with: its new release counts with
// what it has already.
func withoutEnd(moves []data.OpenDeployment, appID string) []data.OpenDeployment {
	out := slices.Clone(moves)
	for i := range out {
		if out[i].AppID == appID {
			out[i].NewTypes = nil
		}
	}
	return out
}

// asStep is moves as a step of the deployment of the app sees them. The step has to fit the quota when
// it needs more than the app had. A deployment that started later has to wait with what it ends with:
// else two of them could refuse each other the room that one can have.
func asStep(moves []data.OpenDeployment, appID string) []data.OpenDeployment {
	out := withoutEnd(moves, appID)
	later := false
	for i := range out {
		if later {
			out[i].NewTypes = nil
		}
		later = later || out[i].AppID == appID
	}
	return out
}

// formationsUse is what the formations of account use. A deployment starts processes of the new
// release before it stops those of the old one. So for each of moves, the app counts with the largest
// of the two releases, of what it had at the start and will have at the end, and of the release
// command, and not with their sum: a deploy fits an account that is full.
func (c *controllerAPI) formationsUse(account string, forms []memoryFormation, moves []data.OpenDeployment) (accountUse, error) {
	var rest, moving []memoryFormation
	for _, f := range forms {
		if partOfDeployment(moves, f.AppID, f.ReleaseID) {
			moving = append(moving, f)
		} else {
			rest = append(rest, f)
		}
	}
	for _, d := range moves {
		app := &ct.App{ID: d.AppID, OwnerAccount: account}
		moving = append(moving, deployFormation(app, d.OldRelease, d.OldTypes, d.Processes, d.Tags),
			deployFormation(app, d.NewRelease, d.NewTypes, d.Processes, d.Tags))
		if d.CommandMB > 0 {
			moving = append(moving, releaseCommandFormation(app, d.NewRelease, d.CommandMB))
		}
	}
	all := append(append([]memoryFormation{}, rest...), moving...)
	hosts, err := c.memoryHosts(all)
	if err != nil {
		return accountUse{}, err
	}
	profiles, err := c.memoryProfiles(all)
	if err != nil {
		return accountUse{}, err
	}

	var sum accountUse
	if sum.memMB, err = accountMemoryMB(account, rest, hosts, profiles); err != nil {
		return accountUse{}, err
	}
	for _, f := range rest {
		sum.procs += positiveProcessCount(f.Processes)
	}
	larger := map[string]accountUse{}
	for _, f := range moving {
		mem, err := formationMemoryMB(f, hosts, profiles)
		if err != nil {
			return accountUse{}, err
		}
		app := larger[f.AppID]
		larger[f.AppID] = accountUse{max(app.procs, positiveProcessCount(f.Processes)), max(app.memMB, mem)}
	}
	for _, use := range larger {
		if sum, err = sum.plus(use); err != nil {
			return accountUse{}, err
		}
	}
	return sum, nil
}

func (c *controllerAPI) useAllowed(account string, use accountUse) error {
	mem, err := memoryQuotaArg(use.memMB)
	if err != nil {
		return err
	}
	return c.quotaAllows(account, 0, use.procs, mem, 0, 0)
}

// quotaExceeded adds why to the refusal err of a quota.
func quotaExceeded(err error, why string) error {
	if refusal, ok := err.(ct.ValidationError); ok && isQuotaExceeded(err) {
		refusal.Message += why
		return refusal
	}
	return err
}

func isQuotaExceeded(err error) bool {
	refusal, ok := err.(ct.ValidationError)
	return ok && strings.HasPrefix(refusal.Message, ct.AccountQuotaExceeded)
}

// releaseCommandFormation is a release command with mb of memory as a process of its release.
func releaseCommandFormation(app *ct.App, releaseID string, mb int64) memoryFormation {
	limit := mb << 20
	return memoryFormation{Owner: app.OwnerAccount, AppID: app.ID, ReleaseID: releaseID, Processes: map[string]int{ct.ProcessTypeRelease: 1},
		Types: map[string]ct.ProcessType{ct.ProcessTypeRelease: {Resources: resource.Resources{resource.TypeMemory: {Limit: &limit}}}}}
}

// enforceDeploy refuses a deployment that needs more than the quota when it is done, or for its
// release command, before it begins. One that needs no more than the app has now can always run, also
// above the quota.
func (c *controllerAPI) enforceDeploy(app *ct.App, releaseID string) error {
	if !scaleQuotaApplies(c, app) {
		return nil
	}
	raw, err := c.releaseRepo.Get(releaseID)
	if err == data.ErrNotFound {
		return nil // the deployment is refused for that
	}
	if err != nil {
		return err
	}
	release := raw.(*ct.Release)
	open, err := c.deploymentRepo.Unfinished(app.ID)
	if err != nil {
		return err
	}
	// Those that wait are done first, so it begins with what the last one leaves.
	ends := map[string]bool{app.ReleaseID: true, release.ID: true}
	var counts map[string]int
	var tags map[string]map[string]string
	for i, d := range open {
		ends[d.OldReleaseID], ends[d.NewReleaseID] = true, true
		if i == 0 {
			counts, tags = d.Processes, d.Tags
		}
	}
	if len(counts) == 0 && app.ReleaseID != "" {
		f, err := c.formationRepo.Get(app.ID, app.ReleaseID)
		if err != nil && err != data.ErrNotFound {
			return err
		}
		if err == nil {
			counts, tags = f.Processes, f.Tags
		}
	}
	if len(open) == 0 && positiveProcessCount(counts) == 0 {
		return nil // it is done at once, without a release command
	}

	forms, err := c.accountFormations(app.OwnerAccount)
	if err != nil {
		return err
	}
	moves, err := c.tenancy.OpenDeployments(app.OwnerAccount)
	if err != nil {
		return err
	}
	after := []memoryFormation{deployFormation(app, release.ID, release.Processes, counts, tags)}
	left := ""
	for _, f := range forms {
		if f.AppID != app.ID || !ends[f.ReleaseID] {
			after = append(after, f)
			if f.AppID == app.ID {
				left = f.ReleaseID
			}
		}
	}
	cur, err := c.formationsUse(app.OwnerAccount, forms, withoutEnd(moves, app.ID))
	if err != nil {
		return err
	}
	oneOffProcs, oneOffMem, err := c.oneOffUsage(app.OwnerAccount)
	if err != nil {
		return err
	}
	// This one counts its release command and its processes with the larger of the two.
	moves = append(withoutApp(moves, app.ID), data.OpenDeployment{AppID: app.ID, NewRelease: release.ID})
	allows := func(forms []memoryFormation) error {
		next, err := c.formationsUse(app.OwnerAccount, forms, moves)
		if err != nil {
			return err
		}
		// A deployment that failed can have left processes of its release. With them the app has more
		// now than it should, and each one that fails would add some.
		if left == "" && next.within(cur) {
			return nil
		}
		if next, err = next.plus(accountUse{oneOffProcs, oneOffMem}); err != nil {
			return err
		}
		return c.useAllowed(app.OwnerAccount, next)
	}
	if err := allows(after); err != nil {
		if left != "" {
			return quotaExceeded(err, fmt.Sprintf("; the app still runs processes of release %s, scale them to 0 or deploy that release", left))
		}
		return err
	}
	if ct.ReleasePhaseNewJob(release) == nil {
		return nil
	}
	command := memoryFormation{Owner: app.OwnerAccount, AppID: app.ID, ReleaseID: release.ID, Processes: map[string]int{ct.ProcessTypeRelease: 1}, Types: release.Processes}
	refused := allows(append(after, command))
	if !isQuotaExceeded(refused) {
		return refused
	}
	jobs, err := c.jobRepo.List(app.ID)
	if err != nil {
		return err
	}
	if ct.ReleasePhaseCompleted(jobs, release.ID) || ct.ReleasePhaseRunning(jobs, release.ID) != nil {
		return nil // it is not started again
	}
	return quotaExceeded(refused, " by the release command, which counts as a process of the app and needs memory of its own (`flynn limit:set release memory=<size>`)")
}

// releaseCommand is the deployment whose release command job is. The command runs before the first
// process of the new release starts, so it counts as one of that release.
func releaseCommand(ctx context.Context, moves []data.OpenDeployment, app *ct.App, job *host.Job) *data.OpenDeployment {
	if !isClusterKey(ctx) || job.Metadata["flynn-controller.type"] != ct.ProcessTypeRelease {
		return nil
	}
	for i, d := range moves {
		if d.AppID == app.ID && d.NewRelease == job.Metadata["flynn-controller.release"] {
			return &moves[i]
		}
	}
	return nil
}

// accountUsed is what the checks of the quota count for account.
func (c *controllerAPI) accountUsed(account string) (*ct.AccountUse, error) {
	usage, err := c.tenancy.Usage(account)
	if err != nil {
		return nil, err
	}
	forms, err := c.accountFormations(account)
	if err != nil {
		return nil, err
	}
	moves, err := c.tenancy.OpenDeployments(account)
	if err != nil {
		return nil, err
	}
	use, err := c.formationsUse(account, forms, moves)
	if err != nil {
		return nil, err
	}
	oneOffProcs, oneOffMem, err := c.oneOffUsage(account)
	if err != nil {
		return nil, err
	}
	if use, err = use.plus(accountUse{oneOffProcs, oneOffMem}); err != nil {
		return nil, err
	}
	mem, err := memoryQuotaArg(use.memMB)
	if err != nil {
		return nil, err
	}
	return &ct.AccountUse{Apps: usage.Apps, Processes: use.procs, MemoryMB: mem, Resources: usage.Resources, Collaborators: usage.Collaborators}, nil
}
