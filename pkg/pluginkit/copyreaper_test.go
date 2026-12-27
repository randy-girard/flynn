package pluginkit

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

const (
	copyPrimary = "db-one-11111"
	copyLeft    = "db-copy-22222"
)

// copyRig is a primary with the copy of a swap that failed.
type copyRig struct {
	*fakeRetired
	CopyReaper
	claimed, released []string
	locked            error
	onClaim           func()
	lost              error
}

func newCopyRig() *copyRig {
	app := func(name, role string) *ct.App {
		made := retiredNow.Add(-31 * time.Minute)
		return &ct.App{ID: "id-" + name, Name: name, CreatedAt: &made, Meta: map[string]string{"flynn-system-app": "true", "role": role}}
	}
	g := &copyRig{fakeRetired: &fakeRetired{
		apps: []*ct.App{nil, app(copyPrimary, "primary"), app(copyLeft, "follower"), {ID: "shop", Name: "shop"}},
		releases: map[string]*ct.Release{
			"id-" + copyPrimary: {Env: map[string]string{"DB": copyPrimary, "DB_ROLE": "primary"}},
			"id-" + copyLeft:    {Env: map[string]string{"DB": copyLeft, "DB_ROLE": "follower", "DB_LEADER": copyPrimary, "DB_ID": "c-1"}},
			"shop":              {Env: map[string]string{"DATABASE_URL": "db://leader." + copyPrimary + ".discoverd/x"}},
		},
		resources: []*ct.Resource{{ID: "r", Apps: []string{"shop"}, Env: map[string]string{"DB": copyPrimary}}},
		jobs:      map[string][]*ct.Job{"id-" + copyPrimary: {{State: ct.JobStateDown}, {State: ct.JobStateUp}}, "id-" + copyLeft: {{State: ct.JobStateUp}}},
		jobErr:    map[string]error{},
	}}
	g.CopyReaper = CopyReaper{
		Copies: SwapCopy{AddOns: AddOns{AppKey: "DB", IDKey: "DB_ID"}, LeaderEnv: "DB_LEADER", RoleEnv: "DB_ROLE",
			Instance: func(n string) bool { return strings.HasPrefix(n, "db-") && strings.Count(n, "-") == 2 },
			Failover: func(env map[string]string) bool { return env["HA"] != "" }},
		Grace:   30 * time.Minute,
		Records: []string{"replaces"},
		Serving: func(leader *ct.App) (bool, error) { return leader.Meta["role"] == "primary", nil },
		Claim: func(app, leader string) (func() error, func(), error) {
			if g.locked != nil {
				return nil, nil, g.locked
			}
			g.claimed = append(g.claimed, app+" "+leader)
			if g.onClaim != nil {
				g.onClaim()
			}
			return func() error { return g.lost }, func() { g.released = append(g.released, app) }, nil
		},
		Delete: func(app string) error { g.deleted = append(g.deleted, app); return nil },
		Now:    func() time.Time { return retiredNow },
	}
	return g
}

func (g *copyRig) copy() *ct.App           { return g.apps[2] }
func (g *copyRig) env() map[string]string  { return g.releases["id-"+copyLeft].Env }
func (g *copyRig) lead() map[string]string { return g.apps[1].Meta }

func TestCopyReaperDeletesALeftover(t *testing.T) {
	g := newCopyRig()
	deleted, err := g.Reap(g)
	if err != nil || !slices.Equal(deleted, []string{copyLeft}) || !slices.Equal(g.deleted, deleted) {
		t.Fatalf("deleted %v %v, %v", deleted, g.deleted, err)
	}
	if want := []string{copyLeft + " " + copyPrimary}; !slices.Equal(g.claimed, want) || !slices.Equal(g.released, []string{copyLeft}) {
		t.Errorf("claimed %v, released %v", g.claimed, g.released)
	}
}

func TestCopyReaperKeepsWhatSomethingNeeds(t *testing.T) {
	no := errors.New("no answer")
	for why, setup := range map[string]func(*copyRig){
		"young":             func(g *copyRig) { at := retiredNow.Add(-29 * time.Minute); g.copy().CreatedAt = &at },
		"of an unknown age": func(g *copyRig) { g.copy().CreatedAt = nil },
		"a resource": func(g *copyRig) {
			g.resources = append(g.resources, &ct.Resource{Env: map[string]string{"DB": copyLeft}})
		},
		"a resource by its app":           func(g *copyRig) { g.resources = append(g.resources, &ct.Resource{ExternalID: "/c/id-" + copyLeft}) },
		"a resource by its id":            func(g *copyRig) { g.resources = append(g.resources, &ct.Resource{ExternalID: "/c/c-1"}) },
		"no resource names any":           func(g *copyRig) { g.resources = []*ct.Resource{{ID: "r", Env: map[string]string{"OTHER": "x"}}} },
		"a failover replica":              func(g *copyRig) { g.env()["HA"] = "true" },
		"not a follower":                  func(g *copyRig) { g.env()["DB_ROLE"] = "primary" },
		"deposed":                         func(g *copyRig) { g.env()["DB_ROLE"] = "deposed" },
		"without a role":                  func(g *copyRig) { delete(g.env(), "DB_ROLE") },
		"without a leader":                func(g *copyRig) { delete(g.env(), "DB_LEADER") },
		"its own leader":                  func(g *copyRig) { g.env()["DB_LEADER"], g.copy().Meta["role"] = copyLeft, "primary" },
		"its leader is gone":              func(g *copyRig) { g.env()["DB_LEADER"] = "db-gone-33333" },
		"its leader is a tenant's app":    func(g *copyRig) { delete(g.lead(), "flynn-system-app") },
		"its leader does not serve":       func(g *copyRig) { g.lead()["role"] = "follower" },
		"its leader is down":              func(g *copyRig) { g.jobs["id-"+copyPrimary] = []*ct.Job{{State: ct.JobStateDown}} },
		"a tenant's app":                  func(g *copyRig) { delete(g.copy().Meta, "flynn-system-app") },
		"the plugin":                      func(g *copyRig) { g.copy().Meta["flynn-plugin"] = "true" },
		"it has a record":                 func(g *copyRig) { g.copy().Meta["replaces"] = "db-old-44444" },
		"a record names it":               func(g *copyRig) { g.lead()["replaces"] = copyLeft },
		"its switch is not settled":       func(g *copyRig) { g.copy().Meta[MetaSwitch] = "{}" },
		"a switch to it is not settled":   func(g *copyRig) { g.lead()[MetaSwitch] = `{"new":{"app":"` + copyLeft + `"}}` },
		"a switch from it is not settled": func(g *copyRig) { g.lead()[MetaSwitch] = `{"old":{"app":"` + copyLeft + `"}}` },
		"an app uses it": func(g *copyRig) {
			g.resources = append(g.resources, &ct.Resource{ID: "r2", Apps: []string{"shop"}, Env: map[string]string{"URL": "db://leader." + copyLeft + ".discoverd/x"}})
			g.releases["shop"].Env["OTHER_URL"] = "db://leader." + copyLeft + ".discoverd/x"
		},
		"another change runs":          func(g *copyRig) { g.locked = ErrLocked },
		"promoted meanwhile":           func(g *copyRig) { g.onClaim = func() { g.env()["DB_ROLE"] = "primary" } },
		"another leader meanwhile":     func(g *copyRig) { g.onClaim = func() { g.env()["DB_LEADER"] = "db-gone-33333" } },
		"unknown: the apps":            func(g *copyRig) { g.onClaim = func() { g.apps[1].Meta[MetaSwitch] = "x" } },
		"unknown: the resources":       func(g *copyRig) { g.resErr = no },
		"unknown: a record":            func(g *copyRig) { g.lead()[MetaSwitch] = "x" },
		"unknown: the release":         func(g *copyRig) { delete(g.releases, "id-"+copyLeft) },
		"unknown: the jobs":            func(g *copyRig) { g.jobErr["id-"+copyPrimary] = no },
		"unknown: whether it serves":   func(g *copyRig) { g.Serving = func(*ct.App) (bool, error) { return true, no } },
		"unknown: discoverd is away":   func(g *copyRig) { g.locked = no },
		"unknown: the lock was lost":   func(g *copyRig) { g.lost = no },
		"unknown: the resources later": func(g *copyRig) { g.onClaim = func() { g.resErr = no } },
	} {
		g := newCopyRig()
		setup(g)
		deleted, err := g.Reap(g)
		if len(deleted)+len(g.deleted) != 0 {
			t.Errorf("%s: deleted %v", why, g.deleted)
		}
		if strings.HasPrefix(why, "unknown") != (err != nil) {
			t.Errorf("%s: err %v", why, err)
		}
		if len(g.claimed) != len(g.released) {
			t.Errorf("%s: a lock was not given back", why)
		}
	}
}

// One instance that cannot be read does not keep the others.
func TestCopyReaperGoesOnAfterAnError(t *testing.T) {
	g := newCopyRig()
	other := *g.copy()
	other.ID, other.Name = "id-db-other-55555", "db-other-55555"
	g.apps = append(g.apps, &other)
	if deleted, err := g.Reap(g); err == nil || !slices.Equal(deleted, []string{copyLeft}) {
		t.Errorf("deleted %v, %v", deleted, err)
	}
}
